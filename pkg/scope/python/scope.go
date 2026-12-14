// Package python implements the Python BuildScope Extractor (Layer 0)
// detecting pyproject.toml / setup.py / requirements.txt / *.py workspaces,
// excluding .venv / __pycache__ / site-packages, and classifying test and
// generated layers.
package python

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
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
	pythonVersionTimeout  = 5 * time.Second
	pythonVersionMaxBytes = 64 << 10
)

var defaultPythonRunner = execguard.NewRunner()

func pythonIsolatedEnv() map[string]string {
	return map[string]string{
		"PYTHONPATH":    "",
		"PYTHONHOME":    "",
		"PYTHONSTARTUP": "",
	}
}

var (
	reqLineRe = regexp.MustCompile(`^\s*([A-Za-z0-9_.\-]+)\s*(?:([=<>!~]+)\s*([^\s;#]+))?`)
)

// Extractor implements spi.ScopeExtractor for Python projects.
type Extractor struct {
	// Runner optionally overrides the subprocess runner used for python
	// version probes. When nil, defaultPythonRunner is used.
	Runner *execguard.Runner
}

// NewExtractor returns a Python ScopeExtractor.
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
	return defaultPythonRunner
}

// BuildSystem returns "python".
func (*Extractor) BuildSystem() string {
	return "python"
}

// Detect reports whether root contains a Python project manifest or Python sources.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	for _, marker := range []string{"pyproject.toml", "setup.py", "setup.cfg", "requirements.txt", "Pipfile"} {
		if fileExists(filepath.Join(root, marker)) {
			return true
		}
	}
	foundPy := false
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if safefs.IsSymlinkDirEntry(d) {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			rel, _ := filepath.Rel(root, path)
			if strings.Count(filepath.ToSlash(rel), "/") > 2 {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".py") {
			foundPy = true
			return fs.SkipAll
		}
		return nil
	})
	return foundPy
}

// Extract discovers all in-scope Python source files under root, computes
// dotted module package names, excludes virtualenvs/caches/site-packages,
// classifies test and generated layers, and extracts external dependencies.
func (e *Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.BuildScope{}, err
	}
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope/python: empty root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/python: abs root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	configID := opts.ConfigID
	if configID == "" {
		configID = "python-default"
	}

	pyVer := e.detectPythonVersion(ctx, absRoot)
	hasSrcLayout := dirExists(filepath.Join(absRoot, "src")) && !fileExists(filepath.Join(absRoot, "src", "__init__.py"))

	var relPaths []string
	err = filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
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
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".py" && ext != ".pyi" {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return nil
		}
		relPaths = append(relPaths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/python: walk %s: %w", absRoot, err)
	}
	sort.Strings(relPaths)

	scope := spi.BuildScope{
		Root:          absRoot,
		BuildSystem:   "python",
		ConfigID:      configID,
		TargetTriple:  "cpython",
		ToolchainHash: sha256Hex([]byte(pyVer)),
		Env:           copyStringMap(opts.Env),
	}

	var digestParts []string
	for _, relSlash := range relPaths {
		absFile := filepath.Join(absRoot, filepath.FromSlash(relSlash))
		raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relSlash, safefs.DefaultMaxSourceFileBytes)
		if err != nil {
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				slog.Warn("scope/python: skipped unsafe or oversized file", "path", relSlash, "error", err)
			}
			continue
		}
		// Skip 0-byte marker files (such as empty __init__.py) because they carry
		// no symbols/imports and sqlite.ComputeLineOffsets returns nil for empty slices.
		if len(raw) == 0 {
			continue
		}
		layer := classifyPythonLayer(relSlash, raw)
		if opts.SkipTests && layer == model.LayerTest {
			continue
		}
		sha := sha256Hex(raw)
		dotted := DottedModuleName(relSlash, hasSrcLayout)
		scope.Files = append(scope.Files, spi.ScopedFile{
			Path:     relSlash,
			AbsPath:  absFile,
			Language: identity.LangPython,
			Package:  dotted,
			Layer:    layer,
			SHA256:   sha,
		})
		digestParts = append(digestParts, relSlash+":"+string(layer)+":"+sha)
	}

	scope.EntryPoints = detectEntryPoints(scope.Files, opts.EntryPoints)
	scope.OutsideModules = readPythonOutsideModules(absRoot)
	scope.ScopeDigest = sha256Hex([]byte(strings.Join(digestParts, "|")))
	return scope, nil
}

// DottedModuleName derives the canonical Python dotted module path from a
// workspace-relative file path.
func DottedModuleName(relSlash string, stripLeadingSrc bool) string {
	p := filepath.ToSlash(filepath.Clean(relSlash))
	if stripLeadingSrc {
		p = strings.TrimPrefix(p, "src/")
	}
	p = strings.TrimSuffix(p, ".pyi")
	p = strings.TrimSuffix(p, ".py")
	p = strings.TrimSuffix(p, "/__init__")
	if p == "__init__" || p == "" {
		return "main"
	}
	return strings.ReplaceAll(p, "/", ".")
}

func shouldSkipDir(name string) bool {
	switch name {
	case ".venv", "venv", ".env", "env", "__pycache__", ".pytest_cache",
		".mypy_cache", ".ruff_cache", "site-packages", "dist-packages",
		".git", "node_modules", "build", "dist", ".tox", ".nox", ".eggs":
		return true
	}
	return strings.HasSuffix(name, ".egg-info")
}

func classifyPythonLayer(relSlash string, content []byte) model.Layer {
	low := strings.ToLower(relSlash)
	base := filepath.Base(low)
	if strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.py") ||
		base == "conftest.py" ||
		strings.HasPrefix(low, "tests/") ||
		strings.Contains(low, "/tests/") ||
		strings.HasPrefix(low, "test/") ||
		strings.Contains(low, "/test/") {
		return model.LayerTest
	}
	if strings.HasSuffix(base, "_pb2.py") || strings.HasSuffix(base, "_pb2_grpc.py") {
		return model.LayerGenerated
	}
	headLen := len(content)
	if headLen > 1024 {
		headLen = 1024
	}
	headLow := strings.ToLower(string(content[:headLen]))
	if strings.Contains(headLow, "@generated") ||
		strings.Contains(headLow, "generated by ") ||
		strings.Contains(headLow, "do not edit") {
		return model.LayerGenerated
	}
	return model.LayerProduction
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
		base := filepath.Base(f.Path)
		if base == "__main__.py" || base == "main.py" || base == "app.py" || base == "manage.py" {
			out = append(out, f.Path)
		}
	}
	sort.Strings(out)
	return out
}

func readPythonOutsideModules(absRoot string) []spi.ExternalModule {
	seen := make(map[string]spi.ExternalModule)

	if reqData, err := safefs.ReadRegularFileUnderRoot(absRoot, "requirements.txt", safefs.DefaultMaxSourceFileBytes); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(reqData))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
				continue
			}
			if m := reqLineRe.FindStringSubmatch(line); len(m) >= 2 {
				name := m[1]
				ver := ""
				if len(m) >= 4 && m[3] != "" {
					ver = m[2] + m[3]
				}
				seen[name] = spi.ExternalModule{Name: name, Version: ver}
			}
		}
	}

	if data, err := safefs.ReadRegularFileUnderRoot(absRoot, "pyproject.toml", safefs.DefaultMaxSourceFileBytes); err == nil {
		inDeps := false
		for _, rawLine := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if strings.HasPrefix(line, "dependencies") && strings.Contains(line, "[") {
				inDeps = true
				if strings.Contains(line, "]") {
					parseInlineTomlDeps(line, seen)
					inDeps = false
				}
				continue
			}
			if inDeps {
				if strings.Contains(line, "]") {
					parseInlineTomlDeps(line, seen)
					inDeps = false
					continue
				}
				parseInlineTomlDeps(line, seen)
			}
		}
	}

	out := make([]spi.ExternalModule, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func parseInlineTomlDeps(line string, seen map[string]spi.ExternalModule) {
	for _, part := range strings.Split(line, "\"") {
		part = strings.TrimSpace(part)
		if part == "" || strings.ContainsAny(part, "[]=,") && !strings.ContainsAny(part, "><=~") {
			continue
		}
		if m := reqLineRe.FindStringSubmatch(part); len(m) >= 2 && m[1] != "dependencies" {
			name := m[1]
			ver := ""
			if len(m) >= 4 && m[3] != "" {
				ver = m[2] + m[3]
			}
			if _, exists := seen[name]; !exists {
				seen[name] = spi.ExternalModule{Name: name, Version: ver}
			}
		}
	}
}

// detectPythonVersion returns the version line of the first interpreter
// that runs. RepoRoot makes execguard skip an interpreter the repository
// ships and run the copy outside it, if any.
func detectPythonVersion(ctx context.Context, dir string) string {
	return NewExtractor().detectPythonVersion(ctx, dir)
}

func (e *Extractor) detectPythonVersion(ctx context.Context, dir string) string {
	runner := e.effectiveRunner()
	for _, bin := range []string{"python3", "python"} {
		res, runErr := runner.Run(ctx, bin, []string{"--version"}, execguard.Options{
			Dir:            dir,
			Timeout:        pythonVersionTimeout,
			MaxOutputBytes: pythonVersionMaxBytes,
			IsolatedHome:   true,
			ExtraEnv:       pythonIsolatedEnv(),
			RepoRoot:       dir,
		})
		if runErr == nil && !res.Truncated {
			if v := strings.TrimSpace(string(res.Stdout)); v != "" {
				return v
			}
			if v := strings.TrimSpace(string(res.Stderr)); v != "" {
				return v
			}
		}
	}
	return "python-structural"
}

func dirExists(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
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
