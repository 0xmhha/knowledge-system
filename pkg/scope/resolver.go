package scope

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// knownBuildSystems lists standard build-system identifiers probed against the
// SPI Registry so polyglot repositories resolve all detected manifests.
var knownBuildSystems = []string{
	"go",
	"tsc",
	"typescript",
	"ts",
	"npm",
	"python",
	"py",
	"gradle",
	"maven",
	"java",
	"cmake",
	"cc",
	"c",
	"cpp",
	"cargo",
	"rust",
}

// ResolveOptions configures two-phase build-scope resolution.
type ResolveOptions struct {
	Languages          []string
	BuildTags          []string
	Env                map[string]string
	SkipTests          bool
	IncludeUnused      bool
	Policies           []spi.ScopePolicy
	FallbackExtensions []string
}

// Resolver orchestrates Phase 0A (build-system manifest discovery) and
// Phase 0B (reachability classification, archive exclusion, and ScopeDigest).
type Resolver struct {
	reg *spi.Registry
}

// NewResolver constructs a Resolver backed by reg (which may be nil for
// manifest-free walk fallback).
func NewResolver(reg *spi.Registry) *Resolver {
	return &Resolver{reg: reg}
}

// Resolve discovers active build-system manifests under root, merges extracted
// scopes, falls back to an archive-filtered walk only when needed, and applies
// Phase 0B reachability & archive policies.
func (r *Resolver) Resolve(ctx context.Context, root string, opts ResolveOptions) (spi.BuildScope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.BuildScope{}, err
	}
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope: empty root")
	}

	absRoot, err := canonicalAbsDir(root)
	if err != nil {
		return spi.BuildScope{}, err
	}

	langFilter := buildLanguageFilter(opts.Languages)
	extractors := r.discoverDetectedExtractors(absRoot, opts.Languages, langFilter)

	scopeOpts := spi.ScopeOptions{
		BuildTags: append([]string(nil), opts.BuildTags...),
		Env:       copyEnvMap(opts.Env),
		SkipTests: opts.SkipTests,
	}

	var (
		extracted       []spi.BuildScope
		coveredLangs    = make(map[string]bool)
		fallbackReasons []string
	)
	for _, ext := range extractors {
		if err := ctx.Err(); err != nil {
			return spi.BuildScope{}, err
		}
		sc, extErr := ext.Extract(ctx, absRoot, scopeOpts)
		if extErr != nil {
			if ctx.Err() != nil {
				return spi.BuildScope{}, ctx.Err()
			}
			fallbackReasons = append(fallbackReasons, strings.ToLower(ext.BuildSystem())+"-fallback")
			continue
		}
		for _, lang := range langsForBuildSystem(ext.BuildSystem()) {
			coveredLangs[lang] = true
		}
		extracted = append(extracted, sc)
	}

	merged := mergeExtractedScopes(absRoot, extracted, opts)

	hasRegistry := r != nil && r.reg != nil
	needWalk := len(extracted) == 0 ||
		(langFilter == nil && (hasRegistry || len(opts.FallbackExtensions) > 0)) ||
		hasUncoveredRequestedLang(langFilter, coveredLangs) ||
		len(opts.FallbackExtensions) > 0
	if needWalk {
		walkFiles, walkErr := r.walkFallbackFiles(ctx, absRoot, opts, langFilter, coveredLangs)
		if walkErr != nil {
			return spi.BuildScope{}, walkErr
		}
		merged.Files = append(merged.Files, walkFiles...)
		if len(extracted) == 0 {
			if merged.BuildSystem == "" {
				merged.BuildSystem = "auto"
			}
			if len(fallbackReasons) > 0 {
				sort.Strings(fallbackReasons)
				merged.ConfigID = "fallback:" + strings.Join(fallbackReasons, ",")
			} else if merged.ConfigID == "" {
				merged.ConfigID = "fallback"
			}
		} else if len(fallbackReasons) > 0 {
			sort.Strings(fallbackReasons)
			if merged.ConfigID == "" {
				merged.ConfigID = "partial+" + strings.Join(fallbackReasons, "+")
			} else {
				merged.ConfigID += "+" + strings.Join(fallbackReasons, "+")
			}
		}
	}

	if langFilter != nil && len(merged.Files) > 0 {
		filtered := make([]spi.ScopedFile, 0, len(merged.Files))
		for _, f := range merged.Files {
			if f.Language == "" || langFilter[strings.ToLower(f.Language)] {
				filtered = append(filtered, f)
			}
		}
		merged.Files = filtered
	}

	return FilterAndClassifyScope(absRoot, merged, opts), nil
}

func (r *Resolver) discoverDetectedExtractors(absRoot string, rawLangs []string, langFilter map[string]bool) []spi.ScopeExtractor {
	if r == nil || r.reg == nil {
		return nil
	}

	bySystem := make(map[string]spi.ScopeExtractor)
	addCandidate := func(ext spi.ScopeExtractor) {
		if ext == nil {
			return
		}
		bs := strings.ToLower(strings.TrimSpace(ext.BuildSystem()))
		if bs == "" {
			return
		}
		if _, exists := bySystem[bs]; exists {
			return
		}
		if langFilter != nil && !buildSystemMatchesLangFilter(bs, langFilter) {
			return
		}
		if ext.Detect(absRoot) {
			bySystem[bs] = ext
		}
	}

	if first, ok := r.reg.DetectScopeExtractor(absRoot); ok {
		addCandidate(first)
	}
	for _, name := range knownBuildSystems {
		if ext, ok := r.reg.ScopeExtractor(name); ok {
			addCandidate(ext)
		}
	}
	for _, raw := range rawLangs {
		for _, part := range strings.Split(raw, ",") {
			if name := strings.ToLower(strings.TrimSpace(part)); name != "" {
				if ext, ok := r.reg.ScopeExtractor(name); ok {
					addCandidate(ext)
				}
			}
		}
	}

	names := make([]string, 0, len(bySystem))
	for bs := range bySystem {
		names = append(names, bs)
	}
	sort.Strings(names)

	out := make([]spi.ScopeExtractor, 0, len(names))
	for _, bs := range names {
		out = append(out, bySystem[bs])
	}
	return out
}

func (r *Resolver) walkFallbackFiles(
	ctx context.Context,
	absRoot string,
	opts ResolveOptions,
	langFilter map[string]bool,
	coveredLangs map[string]bool,
) ([]spi.ScopedFile, error) {
	extFilter := buildExtensionFilter(opts.FallbackExtensions)
	var files []spi.ScopedFile

	err := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relFS, err := filepath.Rel(absRoot, p)
		if err != nil {
			return err
		}
		rel := normalizeRelSlash(relFS)
		if safefs.IsSymlinkDirEntry(d) {
			return nil
		}
		if d.IsDir() {
			if p != absRoot && IsArchiveOrIgnoredPath(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil && info.Size() > safefs.DefaultMaxSourceFileBytes {
			slog.Warn("scope: skipped oversized source file", "path", rel, "size", info.Size(), "limit", safefs.DefaultMaxSourceFileBytes)
			return nil
		}
		if IsArchiveOrIgnoredPath(rel) {
			return nil
		}

		ext := strings.ToLower(filepath.Ext(rel))
		if extFilter != nil && !extFilter[ext] {
			return nil
		}

		lang := r.detectFileLanguage(rel, ext)
		if lang == "" {
			return nil
		}
		if coveredLangs[lang] {
			return nil
		}
		if langFilter != nil && !langFilter[lang] {
			return nil
		}

		layer := classifyLayer(rel)
		if opts.SkipTests && layer == model.LayerTest {
			return nil
		}
		files = append(files, spi.ScopedFile{
			Path:     rel,
			AbsPath:  p,
			Language: lang,
			Layer:    layer,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scope: fallback walk %s: %w", absRoot, err)
	}
	return files, nil
}

func (r *Resolver) detectFileLanguage(rel, ext string) string {
	if r != nil && r.reg != nil {
		if fe, ok := r.reg.FrontendForPath(rel); ok && fe != nil {
			return strings.ToLower(fe.Language())
		}
	}
	return extToLanguage(ext)
}

func mergeExtractedScopes(absRoot string, scopes []spi.BuildScope, opts ResolveOptions) spi.BuildScope {
	merged := spi.BuildScope{
		Root:         absRoot,
		TargetTriple: runtime.GOOS + "/" + runtime.GOARCH,
		Env:          copyEnvMap(opts.Env),
		BuildTags:    append([]string(nil), opts.BuildTags...),
	}
	if len(scopes) == 0 {
		return merged
	}

	var activeSystems []string
	var fallbackSystems []string
	var configIDs []string
	var toolchains []string
	targetTriple := ""

	for _, sc := range scopes {
		bs := strings.ToLower(strings.TrimSpace(sc.BuildSystem))
		if len(sc.Files) > 0 && bs != "" {
			activeSystems = append(activeSystems, bs)
		} else if bs != "" {
			fallbackSystems = append(fallbackSystems, bs)
		}
		if len(sc.Files) > 0 || len(scopes) == 1 {
			if sc.ConfigID != "" {
				configIDs = append(configIDs, sc.ConfigID)
			}
			if sc.ToolchainHash != "" {
				toolchains = append(toolchains, sc.ToolchainHash)
			}
			if targetTriple == "" && sc.TargetTriple != "" {
				targetTriple = sc.TargetTriple
			}
		}
		merged.Files = append(merged.Files, sc.Files...)
		merged.EntryPoints = append(merged.EntryPoints, sc.EntryPoints...)
		merged.OutsideModules = append(merged.OutsideModules, sc.OutsideModules...)
		merged.Inclusions = append(merged.Inclusions, sc.Inclusions...)
	}

	systems := dedupSortedStrings(activeSystems)
	if len(systems) == 0 {
		systems = dedupSortedStrings(fallbackSystems)
	}
	merged.BuildSystem = strings.Join(systems, "+")
	if len(configIDs) > 0 {
		merged.ConfigID = strings.Join(dedupSortedStrings(configIDs), "+")
	} else {
		merged.ConfigID = "default"
	}
	if targetTriple != "" {
		merged.TargetTriple = targetTriple
	}
	if len(toolchains) > 0 {
		merged.ToolchainHash = strings.Join(dedupSortedStrings(toolchains), "+")
	}
	return merged
}

func canonicalAbsDir(root string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("scope: abs root %s: %w", root, err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return "", fmt.Errorf("scope: stat root %s: %w", absRoot, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("scope: root %s is not a directory", absRoot)
	}
	return absRoot, nil
}

func buildLanguageFilter(langs []string) map[string]bool {
	if len(langs) == 0 {
		return nil
	}
	filter := make(map[string]bool, len(langs))
	for _, raw := range langs {
		for _, part := range strings.Split(raw, ",") {
			p := normalizeLangName(part)
			if p == "" {
				continue
			}
			if p == "auto" {
				return nil
			}
			filter[p] = true
		}
	}
	if len(filter) == 0 {
		return nil
	}
	return filter
}

func normalizeLangName(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case "golang":
		return "go"
	case "python":
		return "py"
	case "typescript":
		return "ts"
	case "javascript":
		return "js"
	case "rust":
		return "rs"
	case "solidity":
		return "sol"
	case "c++":
		return "cpp"
	default:
		return p
	}
}

func buildExtensionFilter(exts []string) map[string]bool {
	if len(exts) == 0 {
		return nil
	}
	out := make(map[string]bool, len(exts))
	for _, raw := range exts {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		out[e] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func langsForBuildSystem(bs string) []string {
	switch strings.ToLower(strings.TrimSpace(bs)) {
	case "go", "golang":
		return []string{"go"}
	case "tsc", "typescript", "ts", "npm":
		return []string{"ts", "js"}
	case "python", "py":
		return []string{"py"}
	case "gradle", "maven", "java":
		return []string{"java"}
	case "cmake", "cc":
		return []string{"c", "cpp"}
	case "cargo", "rust":
		return []string{"rs"}
	default:
		norm := normalizeLangName(bs)
		if norm == "" {
			return nil
		}
		return []string{norm}
	}
}

func buildSystemMatchesLangFilter(bs string, langFilter map[string]bool) bool {
	if langFilter == nil {
		return true
	}
	for _, l := range langsForBuildSystem(bs) {
		if langFilter[l] {
			return true
		}
	}
	return false
}

func hasUncoveredRequestedLang(langFilter, coveredLangs map[string]bool) bool {
	for lang := range langFilter {
		if !coveredLangs[lang] {
			return true
		}
	}
	return false
}

func extToLanguage(ext string) string {
	switch strings.ToLower(ext) {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".mts", ".cts":
		return "ts"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "js"
	case ".py", ".pyi":
		return "py"
	case ".rs":
		return "rs"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".c++", ".hpp", ".hh", ".hxx":
		return "cpp"
	case ".proto":
		return "proto"
	case ".sol":
		return "sol"
	default:
		return ""
	}
}

func copyEnvMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k != "" {
			out[k] = v
		}
	}
	return out
}
