// Package rust implements the Rust BuildScope Extractor (Layer 0) over
// Cargo.toml / workspace manifests and optional `cargo metadata --format-version 1 --no-deps --offline`,
// with clean filesystem fallback when cargo is absent.
package rust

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
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	cargoVersionTimeout   = 5 * time.Second
	cargoMetadataTimeout  = 30 * time.Second
	cargoVersionMaxBytes  = 64 << 10
	cargoMetadataMaxBytes = 16 << 20
)

var defaultCargoRunner = execguard.NewRunner()

// prepareCargoOptions resolves toolName outside absRoot and constructs the
// hardened execguard.Options for cargo and rustc runs: an isolated HOME, a
// sanitized PATH (RepoRoot), and execguard.RustToolchainEnvStrict, which pins
// rustc/wrappers/RUSTUP_TOOLCHAIN and fails closed with
// execguard.ErrRustToolchainNotPinned when no operator toolchain is pinned and
// rustup or a repository rust-toolchain override file could select an untrusted
// toolchain.
func (e *Extractor) prepareCargoOptions(absRoot, toolName string, timeout time.Duration, maxBytes int64) (string, execguard.Options, error) {
	toolPath, err := execguard.ResolveTool(toolName, absRoot)
	if err != nil {
		return "", execguard.Options{}, err
	}
	env, err := execguard.RustToolchainEnvStrict(absRoot, toolPath)
	if err != nil {
		return "", execguard.Options{}, err
	}
	return toolPath, execguard.Options{
		Dir:            absRoot,
		Timeout:        timeout,
		MaxOutputBytes: maxBytes,
		IsolatedHome:   true,
		ExtraEnv:       env,
		RepoRoot:       absRoot,
	}, nil
}

// CrateInfo describes a Cargo crate discovered from Cargo.toml or cargo metadata.
type CrateInfo struct {
	Name        string // normalized crate identifier (hyphens -> underscores)
	RawName     string // original Cargo package name
	RelDir      string // workspace-relative directory ("" for root crate)
	ManifestRel string
}

// CargoManifest captures lightweight fields parsed from Cargo.toml.
type CargoManifest struct {
	PackageName      string
	PackageVersion   string
	Edition          string
	WorkspaceMembers []string
	WorkspaceExclude []string
	Dependencies     []spi.ExternalModule
}

// Extractor implements spi.ScopeExtractor for Cargo / Rust workspaces.
type Extractor struct {
	// Runner optionally overrides the subprocess runner used for cargo and
	// rustc probes. When nil, defaultCargoRunner is used.
	Runner *execguard.Runner
}

// NewExtractor returns a Rust Cargo ScopeExtractor.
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
	return defaultCargoRunner
}

// BuildSystem returns "cargo".
func (*Extractor) BuildSystem() string {
	return "cargo"
}

// Detect reports whether root contains a Cargo.toml or standard Rust crate layout.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	if fileExists(filepath.Join(root, "Cargo.toml")) {
		return true
	}
	if fileExists(filepath.Join(root, "src", "main.rs")) || fileExists(filepath.Join(root, "src", "lib.rs")) {
		return true
	}
	return false
}

// Extract discovers all Rust source files, workspace crates, layer
// classifications, entry points, and external dependencies for root.
func (e *Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.BuildScope{}, err
	}
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope/rust: empty root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/rust: abs root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	configID := opts.ConfigID
	if configID == "" {
		configID = "cargo-default"
	}

	manifest, _ := parseCargoTomlUnderRoot(absRoot, "Cargo.toml")
	crates, outsideMods, cargoVer, targetTriple := e.discoverWithCargoMetadata(ctx, absRoot)
	if len(crates) == 0 {
		crates, outsideMods = discoverFallbackCrates(absRoot, manifest)
	}
	if cargoVer == "" {
		cargoVer = e.detectCargoVersion(ctx, absRoot)
	}
	if targetTriple == "" {
		targetTriple = "rust"
	}

	var relPaths []string
	seenFiles := make(map[string]bool)
	for _, crate := range crates {
		crateAbs := absRoot
		if crate.RelDir != "" {
			if err := safefs.CheckRegularDirUnderRoot(absRoot, crate.RelDir); err != nil {
				continue
			}
			crateAbs = filepath.Join(absRoot, filepath.FromSlash(crate.RelDir))
		}
		if !dirExists(crateAbs) {
			continue
		}
		err := filepath.WalkDir(crateAbs, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if safefs.IsSymlinkDirEntry(d) {
				return nil
			}
			if d.IsDir() {
				if shouldSkipDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !safefs.IsRegularDirEntry(d) {
				return nil
			}
			if strings.ToLower(filepath.Ext(d.Name())) != ".rs" {
				return nil
			}
			rel, err := filepath.Rel(absRoot, path)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if !seenFiles[relSlash] {
				seenFiles[relSlash] = true
				relPaths = append(relPaths, relSlash)
			}
			return nil
		})
		if err != nil {
			return spi.BuildScope{}, fmt.Errorf("scope/rust: walk %s: %w", crateAbs, err)
		}
	}
	sort.Strings(relPaths)

	// Sort crates longest RelDir first for exact file -> crate matching.
	sortedCrates := append([]CrateInfo(nil), crates...)
	sort.Slice(sortedCrates, func(i, j int) bool {
		if len(sortedCrates[i].RelDir) != len(sortedCrates[j].RelDir) {
			return len(sortedCrates[i].RelDir) > len(sortedCrates[j].RelDir)
		}
		return sortedCrates[i].RelDir < sortedCrates[j].RelDir
	})

	scope := spi.BuildScope{
		Root:           absRoot,
		BuildSystem:    "cargo",
		ConfigID:       configID,
		TargetTriple:   targetTriple,
		ToolchainHash:  sha256Hex([]byte(cargoVer)),
		Env:            copyStringMap(opts.Env),
		BuildTags:      append([]string(nil), opts.BuildTags...),
		OutsideModules: outsideMods,
	}

	var digestParts []string
	for _, relSlash := range relPaths {
		absFile := filepath.Join(absRoot, filepath.FromSlash(relSlash))
		raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relSlash, safefs.DefaultMaxSourceFileBytes)
		if err != nil {
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				slog.Warn("scope/rust: skipped unsafe or oversized file", "path", relSlash, "error", err)
			}
			continue
		}
		if len(raw) == 0 {
			continue
		}
		layer := classifyRustLayer(relSlash, raw)
		if opts.SkipTests && layer == model.LayerTest {
			continue
		}
		crate := matchCrateForFile(relSlash, sortedCrates)
		modPath := CrateModulePath(relSlash, crate.RelDir, crate.Name)
		sha := sha256Hex(raw)
		scope.Files = append(scope.Files, spi.ScopedFile{
			Path:     relSlash,
			AbsPath:  absFile,
			Language: identity.LangRust,
			Package:  modPath,
			Layer:    layer,
			SHA256:   sha,
		})
		digestParts = append(digestParts, relSlash+":"+string(layer)+":"+sha)
	}

	scope.EntryPoints = detectEntryPoints(scope.Files, opts.EntryPoints)
	scope.ScopeDigest = sha256Hex([]byte(strings.Join(digestParts, "|")))
	return scope, nil
}

// CrateModulePath computes the canonical Rust crate::mod path for relSlash
// inside crateRelDir with normalized crateName.
func CrateModulePath(relSlash, crateRelDir, crateName string) string {
	crate := NormalizeCrateIdent(crateName)
	if crate == "" {
		crate = "crate"
	}
	p := filepath.ToSlash(filepath.Clean(relSlash))
	if crateRelDir != "" && crateRelDir != "." {
		prefix := strings.TrimSuffix(filepath.ToSlash(crateRelDir), "/") + "/"
		p = strings.TrimPrefix(p, prefix)
	}

	switch {
	case p == "src/lib.rs" || p == "src/main.rs":
		return crate
	case p == "build.rs":
		return crate + "::build"
	case strings.HasPrefix(p, "src/bin/"):
		stem := strings.TrimSuffix(strings.TrimPrefix(p, "src/bin/"), ".rs")
		stem = strings.TrimSuffix(stem, "/main")
		return crate + "::" + strings.ReplaceAll(stem, "/", "::")
	case strings.HasPrefix(p, "src/"):
		sub := strings.TrimPrefix(p, "src/")
		sub = strings.TrimSuffix(sub, ".rs")
		sub = strings.TrimSuffix(sub, "/mod")
		if sub == "" || sub == "lib" || sub == "main" {
			return crate
		}
		return crate + "::" + strings.ReplaceAll(sub, "/", "::")
	default:
		sub := strings.TrimSuffix(p, ".rs")
		sub = strings.TrimSuffix(sub, "/mod")
		if sub == "" {
			return crate
		}
		return crate + "::" + strings.ReplaceAll(sub, "/", "::")
	}
}

// NormalizeCrateIdent converts a Cargo package name (e.g. "my-crate") to a
// Rust module identifier ("my_crate").
func NormalizeCrateIdent(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "-", "_")
	return name
}

// ParseCargoToml reads and parses key sections of a Cargo.toml file without
// requiring an external TOML dependency.
func ParseCargoToml(path string) (CargoManifest, error) {
	raw, err := safefs.ReadRegularFileBounded(path, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return CargoManifest{}, err
	}
	return parseCargoTomlBytes(raw), nil
}

func parseCargoTomlUnderRoot(absRoot, relPath string) (CargoManifest, error) {
	raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relPath, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return CargoManifest{}, err
	}
	return parseCargoTomlBytes(raw), nil
}

func parseCargoTomlBytes(raw []byte) CargoManifest {
	var m CargoManifest
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	section := ""
	inArrayKey := ""
	var arrayBuf strings.Builder
	depSeen := make(map[string]bool)

	flushArray := func(key, content string) {
		items := parseTOMLStringArray(content)
		switch {
		case section == "workspace" && key == "members":
			m.WorkspaceMembers = append(m.WorkspaceMembers, items...)
		case section == "workspace" && key == "exclude":
			m.WorkspaceExclude = append(m.WorkspaceExclude, items...)
		}
	}

	for _, rawLine := range lines {
		line := stripTOMLComment(rawLine)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if inArrayKey != "" {
			arrayBuf.WriteByte(' ')
			arrayBuf.WriteString(trimmed)
			if strings.Contains(trimmed, "]") {
				flushArray(inArrayKey, arrayBuf.String())
				inArrayKey = ""
				arrayBuf.Reset()
			}
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			sec := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			sec = strings.Trim(sec, "[]")
			section = strings.ToLower(strings.TrimSpace(sec))
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(trimmed[:eq])
		key = strings.Trim(key, `"'`)
		val := strings.TrimSpace(trimmed[eq+1:])

		if (section == "workspace") && (key == "members" || key == "exclude") {
			if strings.HasPrefix(val, "[") && !strings.Contains(val, "]") {
				inArrayKey = key
				arrayBuf.Reset()
				arrayBuf.WriteString(val)
				continue
			}
			flushArray(key, val)
			continue
		}

		switch section {
		case "package":
			switch key {
			case "name":
				m.PackageName = unquoteTOML(val)
			case "version":
				m.PackageVersion = unquoteTOML(val)
			case "edition":
				m.Edition = unquoteTOML(val)
			}
		case "dependencies", "dev-dependencies", "build-dependencies", "workspace.dependencies":
			if key != "" && !depSeen[key] {
				depSeen[key] = true
				ver := extractDepVersion(val)
				m.Dependencies = append(m.Dependencies, spi.ExternalModule{
					Name:    key,
					Version: ver,
				})
			}
		}
	}
	sort.Slice(m.Dependencies, func(i, j int) bool {
		return m.Dependencies[i].Name < m.Dependencies[j].Name
	})
	return m
}

type cargoMetadataOut struct {
	Packages []struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Version      string `json:"version"`
		ManifestPath string `json:"manifest_path"`
		Dependencies []struct {
			Name string `json:"name"`
			Req  string `json:"req"`
		} `json:"dependencies"`
	} `json:"packages"`
	WorkspaceMembers []string `json:"workspace_members"`
	WorkspaceRoot    string   `json:"workspace_root"`
}

func discoverWithCargoMetadata(ctx context.Context, absRoot string) ([]CrateInfo, []spi.ExternalModule, string, string) {
	return NewExtractor().discoverWithCargoMetadata(ctx, absRoot)
}

func (e *Extractor) discoverWithCargoMetadata(ctx context.Context, absRoot string) ([]CrateInfo, []spi.ExternalModule, string, string) {
	if !fileExists(filepath.Join(absRoot, "Cargo.toml")) {
		return nil, nil, "", ""
	}
	cargoPath, cargoOpts, err := e.prepareCargoOptions(absRoot, "cargo", cargoMetadataTimeout, cargoMetadataMaxBytes)
	if err != nil {
		if errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			slog.Warn("scope/rust: skipping external cargo probe; rustup toolchain is not pinned", "root", absRoot, "error", err)
		}
		return nil, nil, "", ""
	}
	res, err := e.effectiveRunner().Run(ctx, cargoPath, []string{"metadata", "--format-version", "1", "--no-deps", "--offline"}, cargoOpts)
	if err != nil || res.Truncated || len(res.Stdout) == 0 {
		return nil, nil, "", ""
	}
	out := res.Stdout
	var meta cargoMetadataOut
	if err := json.Unmarshal(out, &meta); err != nil {
		return nil, nil, "", ""
	}
	memberSet := make(map[string]bool, len(meta.WorkspaceMembers))
	for _, id := range meta.WorkspaceMembers {
		memberSet[id] = true
	}

	var crates []CrateInfo
	extSeen := make(map[string]spi.ExternalModule)
	for _, pkg := range meta.Packages {
		if len(memberSet) > 0 && !memberSet[pkg.ID] {
			continue
		}
		manAbs := pkg.ManifestPath
		pkgDir := filepath.Dir(manAbs)
		relDir, err := filepath.Rel(absRoot, pkgDir)
		if err != nil || strings.HasPrefix(relDir, "..") {
			if resolved, rerr := filepath.EvalSymlinks(manAbs); rerr == nil {
				pkgDir = filepath.Dir(resolved)
				relDir, err = filepath.Rel(absRoot, pkgDir)
			}
		}
		if err != nil || strings.HasPrefix(relDir, "..") {
			continue
		}
		relDir = filepath.ToSlash(filepath.Clean(relDir))
		if relDir == "." {
			relDir = ""
		}
		if relDir != "" {
			if err := safefs.CheckRegularDirUnderRoot(absRoot, relDir); err != nil {
				continue
			}
		}
		manRel := "Cargo.toml"
		if relDir != "" {
			manRel = relDir + "/Cargo.toml"
		}
		crates = append(crates, CrateInfo{
			Name:        NormalizeCrateIdent(pkg.Name),
			RawName:     pkg.Name,
			RelDir:      relDir,
			ManifestRel: manRel,
		})
		for _, dep := range pkg.Dependencies {
			if dep.Name == "" {
				continue
			}
			if _, ok := extSeen[dep.Name]; !ok {
				extSeen[dep.Name] = spi.ExternalModule{
					Name:    dep.Name,
					Version: dep.Req,
				}
			}
		}
	}
	var outside []spi.ExternalModule
	for _, m := range extSeen {
		outside = append(outside, m)
	}
	sort.Slice(outside, func(i, j int) bool {
		return outside[i].Name < outside[j].Name
	})

	cargoVer := e.readCmdLine(ctx, cargoPath, absRoot, "--version")
	targetTriple := e.detectRustcHostTriple(ctx, absRoot)
	return crates, outside, cargoVer, targetTriple
}

func discoverFallbackCrates(absRoot string, rootManifest CargoManifest) ([]CrateInfo, []spi.ExternalModule) {
	var crates []CrateInfo
	extMap := make(map[string]spi.ExternalModule)
	for _, dep := range rootManifest.Dependencies {
		extMap[dep.Name] = dep
	}

	// Workspace members expansion.
	excludeSet := make(map[string]bool)
	for _, pat := range rootManifest.WorkspaceExclude {
		matches, _ := filepath.Glob(filepath.Join(absRoot, filepath.FromSlash(pat)))
		for _, m := range matches {
			if rel, err := filepath.Rel(absRoot, m); err == nil {
				excludeSet[filepath.ToSlash(filepath.Clean(rel))] = true
			}
		}
	}

	for _, pat := range rootManifest.WorkspaceMembers {
		matches, _ := filepath.Glob(filepath.Join(absRoot, filepath.FromSlash(pat)))
		if len(matches) == 0 {
			matches = []string{filepath.Join(absRoot, filepath.FromSlash(pat))}
		}
		for _, mDir := range matches {
			relDir, err := filepath.Rel(absRoot, mDir)
			if err != nil || strings.HasPrefix(relDir, "..") {
				continue
			}
			relSlash := filepath.ToSlash(filepath.Clean(relDir))
			if relSlash == "." {
				relSlash = ""
			}
			if excludeSet[relSlash] {
				continue
			}
			manRel := "Cargo.toml"
			if relSlash != "" {
				manRel = relSlash + "/Cargo.toml"
			}
			subManifest, err := parseCargoTomlUnderRoot(absRoot, manRel)
			if err != nil {
				continue
			}
			name := subManifest.PackageName
			if name == "" {
				name = filepath.Base(mDir)
			}
			crates = append(crates, CrateInfo{
				Name:        NormalizeCrateIdent(name),
				RawName:     name,
				RelDir:      relSlash,
				ManifestRel: manRel,
			})
			for _, dep := range subManifest.Dependencies {
				if _, exists := extMap[dep.Name]; !exists {
					extMap[dep.Name] = dep
				}
			}
		}
	}

	if rootManifest.PackageName != "" || len(crates) == 0 {
		pkgName := rootManifest.PackageName
		if pkgName == "" {
			pkgName = filepath.Base(absRoot)
		}
		hasRoot := false
		for _, c := range crates {
			if c.RelDir == "" {
				hasRoot = true
				break
			}
		}
		if !hasRoot {
			crates = append(crates, CrateInfo{
				Name:        NormalizeCrateIdent(pkgName),
				RawName:     pkgName,
				RelDir:      "",
				ManifestRel: "Cargo.toml",
			})
		}
	}

	// Remove workspace member names from outside modules.
	crateRawNames := make(map[string]bool, len(crates))
	for _, c := range crates {
		crateRawNames[c.RawName] = true
		crateRawNames[c.Name] = true
	}
	var outside []spi.ExternalModule
	for _, dep := range extMap {
		if crateRawNames[dep.Name] {
			continue
		}
		outside = append(outside, dep)
	}
	sort.Slice(outside, func(i, j int) bool {
		return outside[i].Name < outside[j].Name
	})
	return crates, outside
}

func matchCrateForFile(relSlash string, sortedCrates []CrateInfo) CrateInfo {
	for _, c := range sortedCrates {
		if c.RelDir == "" {
			return c
		}
		if strings.HasPrefix(relSlash, c.RelDir+"/") {
			return c
		}
	}
	if len(sortedCrates) > 0 {
		return sortedCrates[len(sortedCrates)-1]
	}
	return CrateInfo{Name: "crate"}
}

func classifyRustLayer(relSlash string, content []byte) model.Layer {
	low := strings.ToLower(relSlash)
	base := filepath.Base(low)

	if base == "build.rs" ||
		strings.HasSuffix(base, ".pb.rs") ||
		strings.HasSuffix(base, "_generated.rs") ||
		strings.HasPrefix(low, "generated/") ||
		strings.Contains(low, "/generated/") {
		return model.LayerGenerated
	}
	headLen := len(content)
	if headLen > 1024 {
		headLen = 1024
	}
	headLow := strings.ToLower(string(content[:headLen]))
	if strings.Contains(headLow, "@generated") ||
		strings.Contains(headLow, "automatically generated") ||
		strings.Contains(headLow, "generated by ") ||
		strings.Contains(headLow, "do not edit") {
		return model.LayerGenerated
	}

	if strings.HasPrefix(low, "tests/") ||
		strings.Contains(low, "/tests/") ||
		strings.HasPrefix(low, "benches/") ||
		strings.Contains(low, "/benches/") ||
		strings.HasSuffix(base, "_test.rs") ||
		base == "tests.rs" ||
		strings.HasPrefix(base, "test_") ||
		isTestOnlyRustFile(content) {
		return model.LayerTest
	}
	return model.LayerProduction
}

// isTestOnlyRustFile returns true if the file uses crate/file-level #![cfg(test)]
// or begins directly with #[cfg(test)] before any non-test top-level item and has
// no top-level production declarations outside #[cfg(test)].
func isTestOnlyRustFile(content []byte) bool {
	s := string(content)
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	sawCfgTest := false
	inBlockComment := 0
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if inBlockComment > 0 {
			inBlockComment += strings.Count(t, "/*") - strings.Count(t, "*/")
			if inBlockComment < 0 {
				inBlockComment = 0
			}
			continue
		}
		if strings.HasPrefix(t, "/*") {
			inBlockComment += strings.Count(t, "/*") - strings.Count(t, "*/")
			continue
		}
		if strings.HasPrefix(t, "//") {
			continue
		}
		if strings.HasPrefix(t, "#![cfg(test)]") {
			return true
		}
		if strings.HasPrefix(t, "#[cfg(test)]") {
			sawCfgTest = true
			continue
		}
		if strings.HasPrefix(t, "#[") || strings.HasPrefix(t, "#![") {
			continue
		}
		if sawCfgTest {
			// File starts with #[cfg(test)] on its first item. Check if there is any
			// other top-level `pub ` or `fn ` or `struct ` outside? Checking only
			// if there's a second top-level non-cfg item would require braces; handle
			// simple case: if first item is `#[cfg(test)] mod ...`, check whether
			// closing brace of that mod reaches near EOF.
			return isSingleTopLevelBlock(lines, t)
		}
		return false
	}
	return sawCfgTest
}

func isSingleTopLevelBlock(lines []string, firstCodeLine string) bool {
	if !strings.Contains(firstCodeLine, "{") {
		return false
	}
	depth := 0
	started := false
	closedAtLine := -1
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		if !started && (strings.HasPrefix(t, "#[") || strings.HasPrefix(t, "#![")) {
			continue
		}
		for j := 0; j < len(ln); j++ {
			switch ln[j] {
			case '{':
				depth++
				started = true
			case '}':
				if depth > 0 {
					depth--
					if started && depth == 0 && closedAtLine < 0 {
						closedAtLine = i
					}
				}
			}
		}
		if closedAtLine >= 0 && i > closedAtLine {
			// Non-comment code after the #[cfg(test)] block means production+test mix.
			return false
		}
	}
	return closedAtLine >= 0
}

func detectEntryPoints(files []spi.ScopedFile, explicit []string) []string {
	if len(explicit) > 0 {
		out := append([]string(nil), explicit...)
		sort.Strings(out)
		return out
	}
	var out []string
	for _, f := range files {
		if f.Layer != model.LayerProduction {
			continue
		}
		p := filepath.ToSlash(f.Path)
		if p == "src/main.rs" || p == "src/lib.rs" ||
			strings.HasSuffix(p, "/src/main.rs") || strings.HasSuffix(p, "/src/lib.rs") ||
			strings.HasPrefix(p, "src/bin/") || strings.Contains(p, "/src/bin/") {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func shouldSkipDir(name string) bool {
	switch name {
	case "target", ".git", ".cargo", "node_modules", ".idea", ".vscode":
		return true
	}
	return false
}

func detectCargoVersion(ctx context.Context, absRoot string) string {
	return NewExtractor().detectCargoVersion(ctx, absRoot)
}

func (e *Extractor) detectCargoVersion(ctx context.Context, absRoot string) string {
	if v := e.readCmdLine(ctx, "cargo", absRoot, "--version"); v != "" {
		return v
	}
	return "fallback-walker"
}

func (e *Extractor) detectRustcHostTriple(ctx context.Context, absRoot string) string {
	rustcPath, rustcOpts, err := e.prepareCargoOptions(absRoot, "rustc", cargoVersionTimeout, cargoVersionMaxBytes)
	if err != nil {
		if errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			slog.Warn("scope/rust: skipping external rustc probe; rustup toolchain is not pinned", "root", absRoot, "error", err)
		}
		return ""
	}
	res, err := e.effectiveRunner().Run(ctx, rustcPath, []string{"-vV"}, rustcOpts)
	if err != nil || res.Truncated {
		return ""
	}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if strings.HasPrefix(line, "host:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "host:"))
		}
	}
	return ""
}

func (e *Extractor) readCmdLine(ctx context.Context, bin, dir string, args ...string) string {
	toolPath, opts, err := e.prepareCargoOptions(dir, bin, cargoVersionTimeout, cargoVersionMaxBytes)
	if err != nil {
		if errors.Is(err, execguard.ErrRustToolchainNotPinned) {
			slog.Warn("scope/rust: skipping external tool probe; rustup toolchain is not pinned", "root", dir, "tool", bin, "error", err)
		}
		return ""
	}
	res, err := e.effectiveRunner().Run(ctx, toolPath, args, opts)
	if err != nil || res.Truncated {
		return ""
	}
	return strings.TrimSpace(string(bytes.TrimSpace(res.Stdout)))
}

func stripTOMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			switch c {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func parseTOMLStringArray(raw string) []string {
	start := strings.IndexByte(raw, '[')
	end := strings.LastIndexByte(raw, ']')
	if start >= 0 && end > start {
		raw = raw[start+1 : end]
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		s := unquoteTOML(strings.TrimSpace(part))
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func unquoteTOML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func extractDepVersion(val string) string {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, `"`) || strings.HasPrefix(val, `'`) {
		return unquoteTOML(val)
	}
	if strings.HasPrefix(val, "{") {
		idx := strings.Index(val, "version")
		if idx >= 0 {
			rest := val[idx+len("version"):]
			if eq := strings.IndexByte(rest, '='); eq >= 0 {
				rest = strings.TrimSpace(rest[eq+1:])
				if len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'') {
					quote := rest[0]
					if end := strings.IndexByte(rest[1:], quote); end >= 0 {
						return rest[1 : 1+end]
					}
				}
			}
		}
	}
	return ""
}

func fileExists(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.Mode().IsRegular()
}

func dirExists(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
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
