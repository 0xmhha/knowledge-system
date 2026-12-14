// Package cc implements the C/C++ BuildScope Extractor (Layer 0) supporting
// CMake/Ninja compile_commands.json parsing (-D macro defines, -I include paths,
// c vs cpp translation-unit classification, test/generated layer tagging) and
// graceful source-tree fallback when compile_commands.json is absent.
package cc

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
	"runtime"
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
	ccVersionTimeout  = 5 * time.Second
	ccVersionMaxBytes = 64 << 10
)

var defaultCCRunner = execguard.NewRunner()

// Extractor implements spi.ScopeExtractor for C and C++ workspaces.
type Extractor struct {
	// Runner optionally overrides the subprocess runner used for compiler
	// version probes. When nil, defaultCCRunner is used.
	Runner *execguard.Runner
}

// NewExtractor returns a C/C++ ScopeExtractor.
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
	return defaultCCRunner
}

// BuildSystem returns "cmake".
func (*Extractor) BuildSystem() string {
	return "cmake"
}

// Detect reports whether root contains compile_commands.json, CMakeLists.txt,
// Makefile, meson.build, or C/C++ source/header files.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	if findCompileCommands(root) != "" {
		return true
	}
	for _, marker := range []string{"CMakeLists.txt", "Makefile", "GNUmakefile", "meson.build"} {
		if info, err := os.Lstat(filepath.Join(root, marker)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	found := false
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
		if isCCExt(filepath.Ext(d.Name())) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

type compileCommandEntry struct {
	Directory string   `json:"directory"`
	File      string   `json:"file"`
	Arguments []string `json:"arguments"`
	Command   string   `json:"command"`
}

// Extract discovers in-scope C and C++ files under root. If a
// compile_commands.json is found (in root, build/, out/, or cmake-build-*),
// it parses each translation unit's -D macros and -I include paths into
// ScopedFile.CompileArgs. Otherwise it falls back to walking the source tree.
func (e *Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.BuildScope{}, err
	}
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope/cc: empty root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/cc: abs root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	configID := opts.ConfigID
	if configID == "" {
		configID = "cmake-default"
	}

	tcVer := e.detectCCToolchain(ctx, absRoot)
	scope := spi.BuildScope{
		Root:          absRoot,
		BuildSystem:   "cmake",
		ConfigID:      configID,
		TargetTriple:  runtime.GOOS + "-" + runtime.GOARCH,
		ToolchainHash: sha256Hex([]byte(tcVer)),
		Env:           copyStringMap(opts.Env),
	}

	type fileRecord struct {
		relSlash    string
		absPath     string
		lang        string
		compileArgs []string
	}

	recordsByPath := make(map[string]*fileRecord)
	dirLang := make(map[string]string)
	dirArgs := make(map[string][]string)
	outsideIncludeSeen := make(map[string]bool)
	var globalArgs []string

	ccJSONPath := findCompileCommands(absRoot)
	hasCompileDB := ccJSONPath != ""
	if hasCompileDB {
		entries, err := parseCompileCommandsFile(absRoot, ccJSONPath)
		if err != nil {
			return spi.BuildScope{}, err
		}
		for _, ent := range entries {
			if err := ctx.Err(); err != nil {
				return spi.BuildScope{}, err
			}
			baseDir := strings.TrimSpace(ent.Directory)
			if baseDir == "" {
				baseDir = absRoot
			} else if relBase, berr := filepath.Rel(absRoot, baseDir); berr != nil || strings.HasPrefix(relBase, "..") {
				if resolved, err := filepath.EvalSymlinks(baseDir); err == nil {
					baseDir = resolved
				}
			}

			srcPath := strings.TrimSpace(ent.File)
			if srcPath == "" {
				continue
			}
			if !filepath.IsAbs(srcPath) {
				srcPath = filepath.Join(baseDir, srcPath)
			}
			srcPath = filepath.Clean(srcPath)

			rel, err := filepath.Rel(absRoot, srcPath)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			relSlash := filepath.ToSlash(rel)

			tokens := ent.Arguments
			if len(tokens) == 0 && strings.TrimSpace(ent.Command) != "" {
				tokens = splitShellCommand(ent.Command)
			}
			cargs, forcedLang, extIncludes := extractCompileArgs(tokens, baseDir, absRoot)
			for _, inc := range extIncludes {
				if !outsideIncludeSeen[inc] {
					outsideIncludeSeen[inc] = true
					scope.OutsideModules = append(scope.OutsideModules, spi.ExternalModule{
						Name:      filepath.Base(inc),
						LocalPath: inc,
					})
				}
			}

			lang := classifyCCLanguage(relSlash, forcedLang, "")
			if lang == "" {
				continue
			}
			dir := filepath.ToSlash(filepath.Dir(relSlash))
			if lang == identity.LangCPP || dirLang[dir] == "" {
				dirLang[dir] = lang
			}
			if len(dirArgs[dir]) == 0 && len(cargs) > 0 {
				dirArgs[dir] = cargs
			}
			if len(globalArgs) == 0 && len(cargs) > 0 {
				globalArgs = cargs
			}

			if prev, exists := recordsByPath[relSlash]; exists {
				prev.compileArgs = mergeUniqueStrings(prev.compileArgs, cargs)
				if lang == identity.LangCPP {
					prev.lang = identity.LangCPP
				}
			} else {
				recordsByPath[relSlash] = &fileRecord{
					relSlash:    relSlash,
					absPath:     srcPath,
					lang:        lang,
					compileArgs: cargs,
				}
			}
		}
	}

	// Walk workspace for headers (always, because compile_commands.json omits .h/.hpp)
	// and for all C/C++ sources when compile_commands.json is absent.
	var walkedHeaders []string
	err = filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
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
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !isCCExt(ext) {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)

		if isHeaderExt(ext) {
			walkedHeaders = append(walkedHeaders, relSlash)
			return nil
		}
		if hasCompileDB {
			return nil
		}
		lang := classifyCCLanguage(relSlash, "", "")
		if lang == "" {
			return nil
		}
		dir := filepath.ToSlash(filepath.Dir(relSlash))
		if lang == identity.LangCPP || dirLang[dir] == "" {
			dirLang[dir] = lang
		}
		recordsByPath[relSlash] = &fileRecord{
			relSlash: relSlash,
			absPath:  path,
			lang:     lang,
		}
		return nil
	})
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/cc: walk %s: %w", absRoot, err)
	}

	// Materialize header records with peer TU language and inherited compile args.
	sort.Strings(walkedHeaders)
	for _, relSlash := range walkedHeaders {
		if _, exists := recordsByPath[relSlash]; exists {
			continue
		}
		dir := filepath.ToSlash(filepath.Dir(relSlash))
		peerLang := dirLang[dir]
		lang := classifyCCLanguage(relSlash, "", peerLang)
		cargs := dirArgs[dir]
		if len(cargs) == 0 {
			cargs = globalArgs
		}
		recordsByPath[relSlash] = &fileRecord{
			relSlash:    relSlash,
			absPath:     filepath.Join(absRoot, filepath.FromSlash(relSlash)),
			lang:        lang,
			compileArgs: append([]string(nil), cargs...),
		}
	}

	paths := make([]string, 0, len(recordsByPath))
	for p := range recordsByPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var digestParts []string
	var detectedEntries []string

	for _, relSlash := range paths {
		rec := recordsByPath[relSlash]
		raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relSlash, safefs.DefaultMaxSourceFileBytes)
		if err != nil {
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				slog.Warn("scope/cc: skipped unsafe or oversized file", "path", relSlash, "error", err)
			}
			continue
		}
		layer := classifyCCLayer(relSlash, raw)
		if opts.SkipTests && layer == model.LayerTest {
			continue
		}
		sha := sha256Hex(raw)
		pkg := filepath.ToSlash(filepath.Dir(relSlash))
		if pkg == "." {
			pkg = "root"
		}
		scope.Files = append(scope.Files, spi.ScopedFile{
			Path:        relSlash,
			AbsPath:     rec.absPath,
			Language:    rec.lang,
			Package:     pkg,
			Layer:       layer,
			CompileArgs: rec.compileArgs,
			SHA256:      sha,
		})
		digestParts = append(digestParts, relSlash+":"+rec.lang+":"+string(layer)+":"+sha+":"+strings.Join(rec.compileArgs, ","))
		if layer == model.LayerProduction && !isHeaderExt(filepath.Ext(relSlash)) && hasMainFunc(raw) {
			detectedEntries = append(detectedEntries, relSlash)
		}
	}

	if len(opts.EntryPoints) > 0 {
		scope.EntryPoints = append([]string(nil), opts.EntryPoints...)
	} else {
		scope.EntryPoints = detectedEntries
	}
	sort.Strings(scope.EntryPoints)
	sort.Slice(scope.OutsideModules, func(i, j int) bool {
		return scope.OutsideModules[i].LocalPath < scope.OutsideModules[j].LocalPath
	})
	scope.ScopeDigest = sha256Hex([]byte(strings.Join(digestParts, "|")))
	return scope, nil
}

func findCompileCommands(root string) string {
	candidates := []string{
		filepath.Join(root, "compile_commands.json"),
		filepath.Join(root, "build", "compile_commands.json"),
		filepath.Join(root, "out", "compile_commands.json"),
	}
	if matches, err := filepath.Glob(filepath.Join(root, "cmake-build-*", "compile_commands.json")); err == nil {
		sort.Strings(matches)
		candidates = append(candidates, matches...)
	}
	for _, c := range candidates {
		if info, err := os.Lstat(c); err == nil && info.Mode().IsRegular() {
			if dir := filepath.Dir(c); dir != root {
				if err := safefs.CheckRegularDirUnderRoot(root, dir); err != nil {
					continue
				}
			}
			return c
		}
	}
	return ""
}

func parseCompileCommandsFile(absRoot, path string) ([]compileCommandEntry, error) {
	data, err := safefs.ReadRegularFileUnderRoot(absRoot, path, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return nil, fmt.Errorf("scope/cc: read %s: %w", path, err)
	}
	var entries []compileCommandEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("scope/cc: parse %s: %w", path, err)
	}
	return entries, nil
}

// extractCompileArgs extracts -D macros, -I / -isystem include dirs, and -std=
// flags from compiler invocation tokens.
func extractCompileArgs(tokens []string, baseDir, absRoot string) (compileArgs []string, forcedLang string, outsideIncludes []string) {
	seen := make(map[string]bool)
	addArg := func(arg string) {
		if arg == "" || seen[arg] {
			return
		}
		seen[arg] = true
		compileArgs = append(compileArgs, arg)
	}

	normInc := func(inc string) string {
		inc = strings.TrimSpace(inc)
		if inc == "" {
			return ""
		}
		if !filepath.IsAbs(inc) {
			inc = filepath.Join(baseDir, inc)
		}
		inc = filepath.Clean(inc)
		if resolved, err := filepath.EvalSymlinks(inc); err == nil {
			inc = resolved
		}
		if rel, err := filepath.Rel(absRoot, inc); err == nil && !strings.HasPrefix(rel, "..") {
			r := filepath.ToSlash(rel)
			if r == "" {
				r = "."
			}
			return r
		}
		outsideIncludes = append(outsideIncludes, filepath.ToSlash(inc))
		return filepath.ToSlash(inc)
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-D" && i+1 < len(tokens):
			i++
			addArg("-D" + tokens[i])
		case strings.HasPrefix(tok, "-D") && len(tok) > 2:
			addArg(tok)
		case tok == "-I" && i+1 < len(tokens):
			i++
			if p := normInc(tokens[i]); p != "" {
				addArg("-I" + p)
			}
		case strings.HasPrefix(tok, "-I") && len(tok) > 2:
			if p := normInc(tok[2:]); p != "" {
				addArg("-I" + p)
			}
		case tok == "-isystem" && i+1 < len(tokens):
			i++
			if p := normInc(tokens[i]); p != "" {
				addArg("-I" + p)
			}
		case strings.HasPrefix(tok, "-isystem") && len(tok) > len("-isystem"):
			if p := normInc(tok[len("-isystem"):]); p != "" {
				addArg("-I" + p)
			}
		case tok == "-x" && i+1 < len(tokens):
			i++
			switch strings.ToLower(tokens[i]) {
			case "c++", "c++-header":
				forcedLang = identity.LangCPP
			case "c", "c-header":
				forcedLang = identity.LangC
			}
		case strings.HasPrefix(tok, "-std="):
			addArg(tok)
			low := strings.ToLower(tok)
			if strings.Contains(low, "c++") || strings.Contains(low, "gnu++") {
				if forcedLang == "" {
					forcedLang = identity.LangCPP
				}
			}
		}
	}
	return compileArgs, forcedLang, outsideIncludes
}

// splitShellCommand splits a compile_commands "command" string respecting
// single quotes, double quotes, and backslash escapes.
func splitShellCommand(cmd string) []string {
	var args []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false

	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
				continue
			}
			if c == '"' {
				inDouble = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}

		switch c {
		case '\\':
			inToken = true
			if i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
			}
		case '\'':
			inToken = true
			inSingle = true
		case '"':
			inToken = true
			inDouble = true
		case ' ', '\t', '\n', '\r':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			inToken = true
			cur.WriteByte(c)
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}

func classifyCCLanguage(relSlash, forcedLang, peerLang string) string {
	if forcedLang == identity.LangC || forcedLang == identity.LangCPP {
		return forcedLang
	}
	ext := strings.ToLower(filepath.Ext(relSlash))
	switch ext {
	case ".c":
		return identity.LangC
	case ".cc", ".cpp", ".cxx", ".c++", ".hpp", ".hh", ".hxx":
		return identity.LangCPP
	case ".h":
		if peerLang == identity.LangCPP {
			return identity.LangCPP
		}
		return identity.LangC
	default:
		return ""
	}
}

func classifyCCLayer(relSlash string, content []byte) model.Layer {
	low := strings.ToLower(relSlash)
	base := filepath.Base(low)
	stem := strings.TrimSuffix(base, filepath.Ext(base))

	if strings.HasSuffix(stem, "_test") ||
		strings.HasPrefix(stem, "test_") ||
		strings.HasPrefix(low, "test/") ||
		strings.HasPrefix(low, "tests/") ||
		strings.Contains(low, "/test/") ||
		strings.Contains(low, "/tests/") {
		return model.LayerTest
	}

	if strings.HasSuffix(base, ".pb.h") ||
		strings.HasSuffix(base, ".pb.cc") ||
		strings.HasSuffix(base, ".pb-c.h") ||
		strings.HasSuffix(base, ".pb-c.c") ||
		strings.HasSuffix(stem, "_generated") ||
		strings.HasSuffix(stem, ".gen") {
		return model.LayerGenerated
	}

	headLen := len(content)
	if headLen > 1024 {
		headLen = 1024
	}
	headLow := strings.ToLower(string(content[:headLen]))
	if strings.Contains(headLow, "@generated") ||
		strings.Contains(headLow, "do not edit") ||
		strings.Contains(headLow, "generated by ") ||
		strings.Contains(headLow, "auto-generated") {
		return model.LayerGenerated
	}
	return model.LayerProduction
}

func isCCExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".h", ".hpp", ".hh", ".hxx":
		return true
	default:
		return false
	}
}

func isHeaderExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".h", ".hpp", ".hh", ".hxx":
		return true
	default:
		return false
	}
}

func shouldSkipDir(name string) bool {
	if strings.HasPrefix(name, "cmake-build-") {
		return true
	}
	switch name {
	case ".git", ".hg", ".svn", "build", "out", "dist", "node_modules", ".cache", "third_party", "vendor":
		return true
	}
	return false
}

func hasMainFunc(content []byte) bool {
	return bytes.Contains(content, []byte("main(")) || bytes.Contains(content, []byte("main ("))
}

// detectCCToolchain returns the first version line of the first compiler
// tool that runs. RepoRoot makes execguard skip a tool the repository ships
// and run the copy outside it, if any.
func detectCCToolchain(ctx context.Context, root string) string {
	return NewExtractor().detectCCToolchain(ctx, root)
}

func (e *Extractor) detectCCToolchain(ctx context.Context, root string) string {
	runner := e.effectiveRunner()
	for _, bin := range []string{"clangd", "clang", "gcc"} {
		res, runErr := runner.Run(ctx, bin, []string{"--version"}, execguard.Options{
			Dir:            root,
			Timeout:        ccVersionTimeout,
			MaxOutputBytes: ccVersionMaxBytes,
			IsolatedHome:   true,
			RepoRoot:       root,
		})
		if runErr == nil && !res.Truncated {
			line := strings.SplitN(strings.TrimSpace(string(res.Stdout)), "\n", 2)[0]
			if line != "" {
				return line
			}
		}
	}
	return "cc-unknown"
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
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

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
