// Package typescript implements the TypeScript/JavaScript BuildScope
// Extractor (Layer 0) over tsconfig.json / package.json and optional `tsc --listFilesOnly`.
package typescript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	pkgscope "github.com/0xmhha/knowledge-system/pkg/scope"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	tscVersionTimeout   = 5 * time.Second
	tscMetadataTimeout  = 30 * time.Second
	tscVersionMaxBytes  = 64 << 10
	tscMetadataMaxBytes = 16 << 20
)

var defaultTSCRunner = execguard.NewRunner()

func tscIsolatedEnv() map[string]string {
	return map[string]string{
		"NODE_OPTIONS": "",
	}
}

// TSConfig represents relevant fields parsed from tsconfig.json / jsconfig.json.
type TSConfig struct {
	Extends         string   `json:"extends"`
	Include         []string `json:"include"`
	Exclude         []string `json:"exclude"`
	Files           []string `json:"files"`
	CompilerOptions struct {
		BaseURL string              `json:"baseUrl"`
		Paths   map[string][]string `json:"paths"`
		OutDir  string              `json:"outDir"`
		RootDir string              `json:"rootDir"`
	} `json:"compilerOptions"`
}

// Extractor implements spi.ScopeExtractor for TypeScript and JavaScript projects.
type Extractor struct {
	// Runner optionally overrides the subprocess runner used for tsc probes.
	// When nil, defaultTSCRunner is used.
	Runner *execguard.Runner
}

// NewExtractor returns a TypeScript/JavaScript ScopeExtractor.
func NewExtractor() *Extractor {
	return &Extractor{}
}

// WithRunner sets an explicit subprocess runner on e and returns e.
func (e *Extractor) WithRunner(r *execguard.Runner) *Extractor {
	if e == nil {
		e = NewExtractor()
	}
	e.Runner = r
	return e
}

func (e *Extractor) effectiveRunner() *execguard.Runner {
	if e != nil && e.Runner != nil {
		return e.Runner
	}
	return defaultTSCRunner
}

// BuildSystem returns "tsc".
func (*Extractor) BuildSystem() string {
	return "tsc"
}

// Detect reports whether root looks like a TypeScript or JavaScript workspace.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	for _, marker := range []string{"tsconfig.json", "jsconfig.json", "package.json"} {
		if fileExists(filepath.Join(root, marker)) {
			return true
		}
	}
	return false
}

// ParseTSConfig reads and parses tsconfig.json (or jsconfig.json) with JSONC
// comment and trailing-comma tolerance.
func ParseTSConfig(root string) (TSConfig, error) {
	for _, name := range []string{"tsconfig.json", "jsconfig.json"} {
		data, err := safefs.ReadRegularFileUnderRoot(root, name, safefs.DefaultMaxSourceFileBytes)
		if err != nil {
			continue
		}
		p := filepath.Join(root, name)
		return parseTSConfigFile(root, p, data, 0)
	}
	return TSConfig{}, os.ErrNotExist
}

func parseTSConfigFile(root, filePath string, data []byte, depth int) (TSConfig, error) {
	if depth > 5 {
		return TSConfig{}, errors.New("scope/typescript: tsconfig extends cycle")
	}
	clean := stripJSONC(data)
	var cfg TSConfig
	if err := json.Unmarshal(clean, &cfg); err != nil {
		return TSConfig{}, fmt.Errorf("scope/typescript: parse %s: %w", filePath, err)
	}
	if cfg.Extends != "" && strings.HasPrefix(cfg.Extends, ".") {
		basePath := filepath.Join(filepath.Dir(filePath), cfg.Extends)
		baseData, err := safefs.ReadRegularFileUnderRoot(root, basePath, safefs.DefaultMaxSourceFileBytes)
		if err != nil && errors.Is(err, os.ErrNotExist) && filepath.Ext(basePath) == "" {
			basePath += ".json"
			baseData, err = safefs.ReadRegularFileUnderRoot(root, basePath, safefs.DefaultMaxSourceFileBytes)
		}
		if err == nil {
			if baseCfg, err := parseTSConfigFile(root, basePath, baseData, depth+1); err == nil {
				if cfg.CompilerOptions.BaseURL == "" {
					cfg.CompilerOptions.BaseURL = baseCfg.CompilerOptions.BaseURL
				}
				if len(cfg.CompilerOptions.Paths) == 0 && len(baseCfg.CompilerOptions.Paths) > 0 {
					cfg.CompilerOptions.Paths = baseCfg.CompilerOptions.Paths
				} else {
					for k, v := range baseCfg.CompilerOptions.Paths {
						if _, exists := cfg.CompilerOptions.Paths[k]; !exists {
							cfg.CompilerOptions.Paths[k] = v
						}
					}
				}
				if len(cfg.Include) == 0 {
					cfg.Include = baseCfg.Include
				}
				if len(cfg.Exclude) == 0 {
					cfg.Exclude = baseCfg.Exclude
				}
			}
		}
	}
	return cfg, nil
}

// Extract extracts the exact TypeScript/JavaScript BuildScope for root,
// excluding node_modules, build outputs, *.min.js, *.bundle.js, *.d.ts, and
// minified single-line >4KB bundles, while classifying tests and generated files.
func (e *Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.BuildScope{}, err
	}
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope/typescript: empty root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/typescript: abs root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	tsCfg, tsCfgErr := ParseTSConfig(absRoot)
	hasTSConfig := tsCfgErr == nil

	configID := opts.ConfigID
	if configID == "" {
		configID = "tsconfig-default"
	}

	// A tsc the repository ships (node_modules/.bin on PATH) is skipped.
	tscPath, lookErr := execguard.ResolveTool("tsc", absRoot)
	hasTSC := lookErr == nil
	tcVersion := "fallback-walker"
	if hasTSC {
		if v := e.readTSCVersion(ctx, tscPath, absRoot); v != "" {
			tcVersion = v
		}
	}

	var candidateRelPaths []string
	if hasTSC && hasTSConfig {
		if listed, err := e.runTSCListFiles(ctx, tscPath, absRoot); err == nil && len(listed) > 0 {
			candidateRelPaths = listed
		}
	}
	if len(candidateRelPaths) == 0 {
		candidateRelPaths, err = walkTSFiles(absRoot, tsCfg)
		if err != nil {
			return spi.BuildScope{}, err
		}
	}

	scope := spi.BuildScope{
		Root:          absRoot,
		BuildSystem:   "tsc",
		ConfigID:      configID,
		TargetTriple:  "ecmascript",
		ToolchainHash: sha256Hex([]byte(tcVersion)),
		Env:           copyStringMap(opts.Env),
	}

	var digestParts []string
	seen := make(map[string]bool, len(candidateRelPaths))
	sort.Strings(candidateRelPaths)

	for _, relPath := range candidateRelPaths {
		relSlash := filepath.ToSlash(filepath.Clean(relPath))
		if relSlash == "." || strings.HasPrefix(relSlash, "..") || seen[relSlash] {
			continue
		}
		if shouldExcludePath(relSlash, tsCfg) {
			continue
		}
		absFile := filepath.Join(absRoot, filepath.FromSlash(relSlash))
		raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relSlash, safefs.DefaultMaxSourceFileBytes)
		if err != nil {
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				slog.Warn("scope/typescript: skipped unsafe or oversized file", "path", relSlash, "error", err)
			}
			continue
		}
		if isHardExcludedMinifiedOrDecl(relSlash, raw) {
			continue
		}

		layer := classifyLayer(relSlash, raw)
		if opts.SkipTests && layer == model.LayerTest {
			continue
		}
		seen[relSlash] = true

		sha := sha256Hex(raw)
		pkg := filepath.ToSlash(filepath.Dir(relSlash))
		if pkg == "." {
			pkg = ""
		}
		scope.Files = append(scope.Files, spi.ScopedFile{
			Path:     relSlash,
			AbsPath:  absFile,
			Language: languageForTSOrJS(relSlash),
			Package:  pkg,
			Layer:    layer,
			SHA256:   sha,
		})
		digestParts = append(digestParts, relSlash+":"+string(layer)+":"+sha)
	}

	scope.EntryPoints = detectEntryPoints(absRoot, scope.Files)
	scope.OutsideModules = readPackageDeps(absRoot)
	scope.ScopeDigest = sha256Hex([]byte(strings.Join(digestParts, "|")))
	return scope, nil
}

func (e *Extractor) runTSCListFiles(ctx context.Context, tscPath, absRoot string) ([]string, error) {
	res, err := e.effectiveRunner().Run(ctx, tscPath, []string{"--noEmit", "--listFilesOnly"}, execguard.Options{
		Dir:            absRoot,
		Timeout:        tscMetadataTimeout,
		MaxOutputBytes: tscMetadataMaxBytes,
		IsolatedHome:   true,
		ExtraEnv:       tscIsolatedEnv(),
		RepoRoot:       absRoot,
	})
	if res.Truncated {
		return nil, errors.New("scope/typescript: tsc output exceeded capture limit")
	}
	if err != nil && len(res.Stdout) == 0 {
		return nil, err
	}
	out := res.Stdout
	var rels []string
	for _, line := range strings.Split(string(out), "\n") {
		p := strings.TrimSpace(line)
		if p == "" {
			continue
		}
		absP, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(absRoot, absP)
		if err != nil || strings.HasPrefix(rel, "..") {
			if resolved, rerr := filepath.EvalSymlinks(absP); rerr == nil {
				absP = resolved
				rel, err = filepath.Rel(absRoot, absP)
			}
		}
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if strings.Contains(relSlash, "node_modules/") {
			continue
		}
		if isTSSourceExt(relSlash) {
			rels = append(rels, relSlash)
		}
	}
	return rels, nil
}

func walkTSFiles(absRoot string, cfg TSConfig) ([]string, error) {
	var files []string
	err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if safefs.IsSymlinkDirEntry(d) {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			switch name {
			case "node_modules", ".git", "dist", "build", ".next", ".nuxt", "coverage", ".turbo", ".cache":
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if !isTSSourceExt(relSlash) {
			return nil
		}
		if len(cfg.Files) > 0 || len(cfg.Include) > 0 {
			if !matchesTSConfigInclusion(relSlash, cfg) {
				return nil
			}
		}
		files = append(files, relSlash)
		return nil
	})
	return files, err
}

func matchesTSConfigInclusion(relSlash string, cfg TSConfig) bool {
	for _, f := range cfg.Files {
		if filepath.ToSlash(filepath.Clean(f)) == relSlash {
			return true
		}
	}
	if len(cfg.Include) == 0 {
		return true
	}
	for _, pattern := range cfg.Include {
		if matchGlobPattern(filepath.ToSlash(filepath.Clean(pattern)), relSlash) {
			return true
		}
	}
	return false
}

func shouldExcludePath(relSlash string, cfg TSConfig) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		switch seg {
		case "node_modules", ".git", "dist", "build", ".next", "coverage":
			return true
		}
	}
	if cfg.CompilerOptions.OutDir != "" {
		outDir := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(cfg.CompilerOptions.OutDir)), "./")
		if outDir != "" && outDir != "." && (relSlash == outDir || strings.HasPrefix(relSlash, outDir+"/")) {
			return true
		}
	}
	for _, ex := range cfg.Exclude {
		if matchGlobPattern(filepath.ToSlash(filepath.Clean(ex)), relSlash) {
			return true
		}
	}
	return false
}

func isHardExcludedMinifiedOrDecl(relSlash string, content []byte) bool {
	lower := strings.ToLower(relSlash)
	for _, suf := range []string{
		".min.js", ".min.mjs", ".min.cjs",
		".bundle.js", ".bundle.mjs", ".bundle.cjs",
		".chunk.js",
		".d.ts", ".d.mts", ".d.cts",
	} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	// Detect minified single-line >4KB bundles even without .min.js filename.
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			if i-start > pkgscope.MinifiedLineBytes {
				return true
			}
			start = i + 1
		}
	}
	return len(content)-start > pkgscope.MinifiedLineBytes
}

func classifyLayer(relSlash string, content []byte) model.Layer {
	lower := strings.ToLower(relSlash)
	base := filepath.Base(lower)
	if strings.Contains(lower, "/__tests__/") ||
		strings.HasPrefix(lower, "__tests__/") ||
		strings.Contains(lower, "/__mocks__/") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".test.mts") ||
		strings.HasSuffix(base, ".test.cts") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".spec.tsx") ||
		strings.HasSuffix(base, ".spec.mts") ||
		strings.HasSuffix(base, ".spec.cts") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".test.jsx") ||
		strings.HasSuffix(base, ".test.mjs") ||
		strings.HasSuffix(base, ".test.cjs") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasSuffix(base, ".spec.jsx") ||
		strings.HasSuffix(base, ".spec.mjs") ||
		strings.HasSuffix(base, ".spec.cjs") {
		return model.LayerTest
	}
	if strings.HasSuffix(base, ".gen.ts") ||
		strings.HasSuffix(base, ".gen.js") ||
		strings.HasSuffix(base, ".generated.ts") ||
		strings.HasSuffix(base, ".generated.js") ||
		strings.HasSuffix(base, ".pb.ts") ||
		strings.HasSuffix(base, ".pb.js") ||
		pkgscope.IsMinifiedOrGenerated(relSlash, content) {
		return model.LayerGenerated
	}
	return model.LayerProduction
}

func isTSSourceExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

func languageForTSOrJS(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".js", ".jsx", ".mjs", ".cjs":
		return identity.LangJS
	default:
		return identity.LangTS
	}
}

func matchGlobPattern(pattern, rel string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	rel = strings.TrimPrefix(rel, "./")
	if pattern == "" {
		return false
	}
	if pattern == "**/*" || pattern == "**" {
		return true
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return rel == prefix || strings.HasPrefix(rel, prefix+"/")
	}
	if strings.Contains(pattern, "**") {
		parts := strings.SplitN(pattern, "**", 2)
		prefix := strings.TrimSuffix(parts[0], "/")
		suffix := strings.TrimPrefix(parts[1], "/")
		if prefix != "" && !strings.HasPrefix(rel, prefix) {
			return false
		}
		if suffix == "" || suffix == "*" {
			return true
		}
		if strings.HasPrefix(suffix, "*.") {
			return strings.HasSuffix(rel, strings.TrimPrefix(suffix, "*"))
		}
		ok, _ := filepath.Match(suffix, filepath.Base(rel))
		return ok
	}
	if !strings.ContainsAny(pattern, "*?") {
		// Directory name in tsconfig include/exclude (e.g., "src" or "dist")
		return rel == pattern || strings.HasPrefix(rel, pattern+"/")
	}
	ok, _ := filepath.Match(pattern, rel)
	return ok
}

func detectEntryPoints(absRoot string, files []spi.ScopedFile) []string {
	var out []string
	if data, err := safefs.ReadRegularFileUnderRoot(absRoot, "package.json", safefs.DefaultMaxSourceFileBytes); err == nil {
		var pkg struct {
			Main   string `json:"main"`
			Module string `json:"module"`
		}
		if json.Unmarshal(data, &pkg) == nil {
			for _, cand := range []string{pkg.Main, pkg.Module} {
				if cand != "" {
					out = append(out, filepath.ToSlash(filepath.Clean(cand)))
				}
			}
		}
	}
	if len(out) == 0 {
		for _, f := range files {
			if f.Path == "src/index.ts" || f.Path == "index.ts" || f.Path == "src/main.ts" ||
				f.Path == "src/index.js" || f.Path == "index.js" || f.Path == "src/main.js" {
				out = append(out, f.Path)
			}
		}
	}
	sort.Strings(out)
	return out
}

func readPackageDeps(absRoot string) []spi.ExternalModule {
	data, err := safefs.ReadRegularFileUnderRoot(absRoot, "package.json", safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return nil
	}
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil
	}
	seen := make(map[string]spi.ExternalModule)
	for k, v := range pkg.Dependencies {
		seen[k] = spi.ExternalModule{Name: k, Version: v}
	}
	for k, v := range pkg.DevDependencies {
		if _, ok := seen[k]; !ok {
			seen[k] = spi.ExternalModule{Name: k, Version: v}
		}
	}
	out := make([]spi.ExternalModule, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (e *Extractor) readTSCVersion(ctx context.Context, tscPath, dir string) string {
	res, err := e.effectiveRunner().Run(ctx, tscPath, []string{"--version"}, execguard.Options{
		Dir:            dir,
		Timeout:        tscVersionTimeout,
		MaxOutputBytes: tscVersionMaxBytes,
		IsolatedHome:   true,
		ExtraEnv:       tscIsolatedEnv(),
		RepoRoot:       dir,
	})
	if err != nil || res.Truncated {
		return ""
	}
	return strings.TrimSpace(string(res.Stdout))
}

func stripJSONC(src []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(src))
	inString := false
	inLineComment := false
	inBlockComment := false
	escaped := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
				out.WriteByte(c)
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inString {
			out.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if src[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		out.WriteByte(c)
	}

	// Remove trailing commas before '}' or ']'.
	raw := out.Bytes()
	var finalBuf bytes.Buffer
	finalBuf.Grow(len(raw))
	inString = false
	escaped = false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			finalBuf.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			finalBuf.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
				j++
			}
			if j < len(raw) && (raw[j] == '}' || raw[j] == ']') {
				continue
			}
		}
		finalBuf.WriteByte(c)
	}
	return finalBuf.Bytes()
}

func fileExists(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.Mode().IsRegular()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func copyStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
