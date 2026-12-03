// Package golang implements the Go BuildScope Extractor (Layer 0) over
// `go list -json -e` respecting build tags, CGO_ENABLED, GOOS, and GOARCH.
package golang

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

var goGeneratedRe = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// Extractor implements spi.ScopeExtractor for Go modules using `go list`.
type Extractor struct{}

// NewExtractor returns a Go ScopeExtractor.
func NewExtractor() *Extractor {
	return &Extractor{}
}

// BuildSystem returns "go".
func (*Extractor) BuildSystem() string {
	return "go"
}

// Detect reports whether root contains a go.mod file.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(root, "go.mod"))
	return err == nil && !info.IsDir()
}

type goListPackage struct {
	ImportPath   string        `json:"ImportPath"`
	Name         string        `json:"Name"`
	Dir          string        `json:"Dir"`
	Standard     bool          `json:"Standard"`
	GoFiles      []string      `json:"GoFiles"`
	CgoFiles     []string      `json:"CgoFiles"`
	TestGoFiles  []string      `json:"TestGoFiles"`
	XTestGoFiles []string      `json:"XTestGoFiles"`
	Module       *goListModule `json:"Module"`
	Error        *struct {
		Err string `json:"Err"`
	} `json:"Error"`
}

type goListModule struct {
	Path    string        `json:"Path"`
	Version string        `json:"Version"`
	Main    bool          `json:"Main"`
	Dir     string        `json:"Dir"`
	Replace *goListModule `json:"Replace"`
}

// Extract runs `go list -json -e -deps` in root using opts (including Env like
// CGO_ENABLED=0, GOOS, GOARCH, and BuildTags) to construct an exact BuildScope.
func (*Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope/golang: empty root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/golang: abs root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	if info, err := os.Stat(filepath.Join(absRoot, "go.mod")); err != nil || info.IsDir() {
		return spi.BuildScope{}, fmt.Errorf("scope/golang: go.mod not found in %s", absRoot)
	}

	goBin := opts.GoBinary
	if goBin == "" {
		goBin = "go"
	}
	goPath, err := exec.LookPath(goBin)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/golang: go binary %q not found: %w", goBin, err)
	}

	env := buildSubprocessEnv(opts.Env)

	goos, goarch, cgoEnabled, err := readGoTargetEnv(ctx, goPath, absRoot, env)
	if err != nil {
		return spi.BuildScope{}, err
	}
	goVer, err := readGoVersion(ctx, goPath, absRoot, env)
	if err != nil {
		return spi.BuildScope{}, err
	}

	configID := opts.ConfigID
	if configID == "" {
		configID = fmt.Sprintf("%s-%s-cgo%s", goos, goarch, cgoEnabled)
		if len(opts.BuildTags) > 0 {
			tags := append([]string(nil), opts.BuildTags...)
			sort.Strings(tags)
			configID += "+tags-" + strings.Join(tags, ",")
		}
	}

	tcHash := sha256Hex([]byte(fmt.Sprintf("%s|%s/%s|cgo=%s", goVer, goos, goarch, cgoEnabled)))

	patterns := opts.EntryPoints
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	args := []string{"list", "-json", "-e", "-deps"}
	if len(opts.BuildTags) > 0 {
		args = append(args, "-tags", strings.Join(opts.BuildTags, ","))
	}
	args = append(args, patterns...)

	out, stderrText, err := runCmd(ctx, goPath, absRoot, env, args...)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/golang: go list failed (%s): %w", strings.TrimSpace(stderrText), err)
	}

	scope := spi.BuildScope{
		Root:          absRoot,
		BuildSystem:   "go",
		ConfigID:      configID,
		TargetTriple:  goos + "/" + goarch,
		ToolchainHash: tcHash,
		Env:           copyStringMap(opts.Env),
		BuildTags:     append([]string(nil), opts.BuildTags...),
	}

	seenFile := make(map[string]spi.ScopedFile)
	seenMod := make(map[string]spi.ExternalModule)
	seenEntry := make(map[string]struct{})

	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg goListPackage
		if err := dec.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return spi.BuildScope{}, fmt.Errorf("scope/golang: decode go list json: %w", err)
		}
		if pkg.Standard || pkg.Module == nil {
			continue
		}
		if !pkg.Module.Main {
			if _, ok := seenMod[pkg.Module.Path]; !ok {
				ext := spi.ExternalModule{
					Name:      pkg.Module.Path,
					Version:   pkg.Module.Version,
					LocalPath: pkg.Module.Dir,
				}
				if pkg.Module.Replace != nil {
					ext.Replace = pkg.Module.Replace.Path
					if pkg.Module.Replace.Version != "" {
						ext.Replace += "@" + pkg.Module.Replace.Version
					}
					if pkg.Module.Replace.Dir != "" {
						ext.LocalPath = pkg.Module.Replace.Dir
					}
				}
				seenMod[pkg.Module.Path] = ext
			}
			continue
		}

		pkgDir := pkg.Dir
		if resolved, err := filepath.EvalSymlinks(pkgDir); err == nil {
			pkgDir = resolved
		}
		relDir, err := filepath.Rel(absRoot, pkgDir)
		if err != nil || strings.HasPrefix(relDir, "..") {
			continue
		}

		if pkg.Name == "main" {
			seenEntry[pkg.ImportPath] = struct{}{}
		}

		addFiles := func(names []string, pkgPath string, forceTest bool) error {
			for _, name := range names {
				if filepath.Ext(name) != ".go" {
					continue
				}
				absFile := filepath.Join(pkgDir, name)
				relFile := filepath.ToSlash(filepath.Join(relDir, name))
				if _, exists := seenFile[relFile]; exists {
					continue
				}
				content, err := os.ReadFile(absFile)
				if err != nil {
					return fmt.Errorf("scope/golang: read %s: %w", absFile, err)
				}
				layer := model.LayerProduction
				if forceTest {
					layer = model.LayerTest
				} else if isGeneratedGoSource(content) {
					layer = model.LayerGenerated
				}
				seenFile[relFile] = spi.ScopedFile{
					Path:     relFile,
					AbsPath:  absFile,
					Language: "go",
					Package:  pkgPath,
					Layer:    layer,
					SHA256:   sha256Hex(content),
				}
			}
			return nil
		}

		if err := addFiles(pkg.GoFiles, pkg.ImportPath, false); err != nil {
			return spi.BuildScope{}, err
		}
		if err := addFiles(pkg.CgoFiles, pkg.ImportPath, false); err != nil {
			return spi.BuildScope{}, err
		}
		if !opts.SkipTests {
			if err := addFiles(pkg.TestGoFiles, pkg.ImportPath, true); err != nil {
				return spi.BuildScope{}, err
			}
			if err := addFiles(pkg.XTestGoFiles, pkg.ImportPath+"_test", true); err != nil {
				return spi.BuildScope{}, err
			}
		}
	}

	scope.Files = make([]spi.ScopedFile, 0, len(seenFile))
	for _, sf := range seenFile {
		scope.Files = append(scope.Files, sf)
	}
	sort.Slice(scope.Files, func(i, j int) bool {
		return scope.Files[i].Path < scope.Files[j].Path
	})

	scope.EntryPoints = make([]string, 0, len(seenEntry))
	for ep := range seenEntry {
		scope.EntryPoints = append(scope.EntryPoints, ep)
	}
	sort.Strings(scope.EntryPoints)

	scope.OutsideModules = make([]spi.ExternalModule, 0, len(seenMod))
	for _, mod := range seenMod {
		scope.OutsideModules = append(scope.OutsideModules, mod)
	}
	sort.Slice(scope.OutsideModules, func(i, j int) bool {
		return scope.OutsideModules[i].Name < scope.OutsideModules[j].Name
	})

	scope.ScopeDigest = computeScopeDigest(scope)
	return scope, nil
}

func computeScopeDigest(s spi.BuildScope) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s\n", s.BuildSystem, s.ConfigID, s.TargetTriple, s.ToolchainHash)
	for _, ep := range s.EntryPoints {
		_, _ = fmt.Fprintf(h, "ep:%s\n", ep)
	}
	for _, f := range s.Files {
		_, _ = fmt.Fprintf(h, "f:%s|%s|%s|%s\n", f.Path, f.Layer, f.Package, f.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isGeneratedGoSource(src []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(src))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "package ") {
			return false
		}
		if goGeneratedRe.MatchString(line) {
			return true
		}
	}
	return false
}

func buildSubprocessEnv(overrides map[string]string) []string {
	base := os.Environ()
	if len(overrides) == 0 {
		return base
	}
	envMap := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range overrides {
		envMap[k] = v
	}
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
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

func readGoTargetEnv(ctx context.Context, goBin, dir string, env []string) (goos, goarch, cgo string, err error) {
	out, stderrText, err := runCmd(ctx, goBin, dir, env, "env", "-json", "GOOS", "GOARCH", "CGO_ENABLED")
	if err != nil {
		return "", "", "", fmt.Errorf("scope/golang: go env failed (%s): %w", strings.TrimSpace(stderrText), err)
	}
	var parsed struct {
		GOOS       string `json:"GOOS"`
		GOARCH     string `json:"GOARCH"`
		CGOEnabled string `json:"CGO_ENABLED"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return "", "", "", fmt.Errorf("scope/golang: decode go env json: %w", err)
	}
	if parsed.CGOEnabled == "" {
		parsed.CGOEnabled = "0"
	}
	return parsed.GOOS, parsed.GOARCH, parsed.CGOEnabled, nil
}

func readGoVersion(ctx context.Context, goBin, dir string, env []string) (string, error) {
	out, stderrText, err := runCmd(ctx, goBin, dir, env, "version")
	if err != nil {
		return "", fmt.Errorf("scope/golang: go version failed (%s): %w", strings.TrimSpace(stderrText), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func runCmd(ctx context.Context, bin, dir string, env []string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.String(), err
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
