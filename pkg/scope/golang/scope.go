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
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

var goGeneratedRe = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

var defaultGoRunner = &execguard.Runner{
	DefaultTimeout: execguard.DefaultTimeout,
	MaxOutputBytes: 64 * 1024 * 1024,
	AllowedEnvKeys: execguard.DefaultGoEnvAllowlist(),
}

// Extractor implements spi.ScopeExtractor for Go modules using `go list`.
type Extractor struct {
	// Runner optionally overrides the subprocess runner used for `go`
	// invocations. When nil, defaultGoRunner is used.
	Runner *execguard.Runner
}

// NewExtractor returns a Go ScopeExtractor.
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
	return defaultGoRunner
}

// BuildSystem returns "go".
func (*Extractor) BuildSystem() string {
	return "go"
}

// Detect reports whether root contains a regular go.mod file.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(root, "go.mod"))
	return err == nil && info.Mode().IsRegular()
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
func (e *Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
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
	if info, err := os.Lstat(filepath.Join(absRoot, "go.mod")); err != nil || !info.Mode().IsRegular() {
		return spi.BuildScope{}, fmt.Errorf("scope/golang: go.mod not found in %s", absRoot)
	}

	goBin := opts.GoBinary
	if goBin == "" {
		goBin = "go"
	}
	// A go binary the repository ships is never run.
	goPath, err := execguard.ResolveTool(goBin, absRoot)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/golang: go binary %q not found: %w", goBin, err)
	}

	extraEnv := buildSubprocessEnvForRepo(absRoot, opts.Env)

	goos, goarch, cgoEnabled, err := e.readGoTargetEnv(ctx, goPath, absRoot, extraEnv)
	if err != nil {
		return spi.BuildScope{}, err
	}
	goVer, err := e.readGoVersion(ctx, goPath, absRoot, extraEnv)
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

	args := []string{"list", "-json", "-e", "-deps", "-buildvcs=false"}
	if len(opts.BuildTags) > 0 {
		args = append(args, "-tags", strings.Join(opts.BuildTags, ","))
	}
	args = append(args, patterns...)

	out, stderrText, err := e.runCmd(ctx, goPath, absRoot, extraEnv, args...)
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
		relDir, err := filepath.Rel(absRoot, pkgDir)
		if err != nil || strings.HasPrefix(relDir, "..") {
			if resolved, rerr := filepath.EvalSymlinks(pkgDir); rerr == nil {
				if rrel, rerr2 := filepath.Rel(absRoot, resolved); rerr2 == nil && !strings.HasPrefix(rrel, "..") {
					pkgDir = resolved
					relDir = rrel
				} else {
					continue
				}
			} else {
				continue
			}
		}
		if relDir != "." {
			if err := safefs.CheckRegularDirUnderRoot(absRoot, relDir); err != nil {
				slog.Warn("scope/golang: skipped unsafe package directory", "path", relDir, "error", err)
				continue
			}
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
				content, err := safefs.ReadRegularFileUnderRoot(absRoot, relFile, safefs.DefaultMaxSourceFileBytes)
				if err != nil {
					if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
						slog.Warn("scope/golang: skipped unsafe or oversized file", "path", relFile, "error", err)
						continue
					}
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

func buildSubprocessEnvForRepo(repoRoot string, overrides map[string]string) map[string]string {
	return execguard.BuildGoEnvMap(execguard.GoEnvOptions{
		RepoDir:                repoRoot,
		Extra:                  overrides,
		AllowNetworkProxy:      overrides["GOPROXY"] != "",
		AllowToolchainDownload: overrides["GOTOOLCHAIN"] != "",
	})
}

func buildSubprocessEnv(overrides map[string]string) map[string]string {
	return buildSubprocessEnvForRepo("", overrides)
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

func (e *Extractor) readGoTargetEnv(ctx context.Context, goBin, dir string, extraEnv map[string]string) (goos, goarch, cgo string, err error) {
	out, stderrText, err := e.runCmd(ctx, goBin, dir, extraEnv, "env", "-json", "GOOS", "GOARCH", "CGO_ENABLED")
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

func (e *Extractor) readGoVersion(ctx context.Context, goBin, dir string, extraEnv map[string]string) (string, error) {
	out, stderrText, err := e.runCmd(ctx, goBin, dir, extraEnv, "version")
	if err != nil {
		return "", fmt.Errorf("scope/golang: go version failed (%s): %w", strings.TrimSpace(stderrText), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (e *Extractor) runCmd(ctx context.Context, bin, dir string, extraEnv map[string]string, args ...string) ([]byte, string, error) {
	return runCmdWithRunner(ctx, e.effectiveRunner(), bin, dir, extraEnv, args...)
}

func runCmd(ctx context.Context, bin, dir string, extraEnv map[string]string, args ...string) ([]byte, string, error) {
	return runCmdWithRunner(ctx, defaultGoRunner, bin, dir, extraEnv, args...)
}

// runCmdWithRunner runs the go command in the repository at dir. RepoRoot
// keeps the tools go starts itself, such as the cgo compiler, on a PATH without
// repository entries.
func runCmdWithRunner(ctx context.Context, runner *execguard.Runner, bin, dir string, extraEnv map[string]string, args ...string) ([]byte, string, error) {
	res, err := runner.Run(ctx, bin, args, execguard.Options{
		Dir:      dir,
		ExtraEnv: extraEnv,
		RepoRoot: dir,
	})
	if err != nil {
		return res.Stdout, string(res.Stderr), err
	}
	if res.Truncated {
		return res.Stdout, string(res.Stderr), errors.New("scope/golang: subprocess output exceeded capture limit")
	}
	return res.Stdout, string(res.Stderr), nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
