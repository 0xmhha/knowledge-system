// Package java implements the Java BuildScope Extractor (Layer 0) over
// Gradle (build.gradle / build.gradle.kts), Maven (pom.xml), and standard
// src/main/java & src/test/java layouts.
package java

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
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
	javaVersionTimeout  = 5 * time.Second
	javaVersionMaxBytes = 64 << 10
)

var defaultJavaRunner = execguard.NewRunner()

func javaIsolatedEnv() map[string]string {
	env := map[string]string{
		"JAVA_TOOL_OPTIONS": "",
		"_JAVA_OPTIONS":     "",
		"JDK_JAVA_OPTIONS":  "",
	}
	if v, ok := os.LookupEnv("JAVA_HOME"); ok && v != "" {
		env["JAVA_HOME"] = v
	}
	return env
}

var (
	javaPkgRe     = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_][A-Za-z0-9_.]*)\s*;`)
	gradleDepRe   = regexp.MustCompile(`(?m)^\s*(?:implementation|api|compileOnly|runtimeOnly|testImplementation|annotationProcessor)\s*\(?\s*["']([^:"'\s]+:[^:"'\s]+)(?::([^"'\s)]+))?["']`)
	generatedAnRe = regexp.MustCompile(`@(?:javax\.annotation\.|jakarta\.annotation\.)?Generated\b`)
)

// Extractor implements spi.ScopeExtractor for Gradle and Maven Java projects.
type Extractor struct {
	buildSystem string
	// Runner optionally overrides the subprocess runner used for javac
	// version probes. When nil, defaultJavaRunner is used.
	Runner *execguard.Runner
}

// NewExtractor returns a Java ScopeExtractor (default BuildSystem "gradle",
// detecting both Gradle and Maven manifests).
func NewExtractor() *Extractor {
	return &Extractor{buildSystem: "gradle"}
}

// NewMavenExtractor returns a Java ScopeExtractor whose BuildSystem() reports "maven".
func NewMavenExtractor() *Extractor {
	return &Extractor{buildSystem: "maven"}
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
	return defaultJavaRunner
}

// BuildSystem returns "gradle" or "maven".
func (e *Extractor) BuildSystem() string {
	if e != nil && e.buildSystem != "" {
		return e.buildSystem
	}
	return "gradle"
}

// Detect reports whether root contains pom.xml, build.gradle(.kts), or Java sources under src/.
func (*Extractor) Detect(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	for _, marker := range []string{"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"} {
		if fileExists(filepath.Join(root, marker)) {
			return true
		}
	}
	foundJava := false
	srcDir := filepath.Join(root, "src")
	walkRoot := root
	if dirExists(srcDir) {
		walkRoot = srcDir
	}
	_ = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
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
			rel, _ := filepath.Rel(walkRoot, path)
			if strings.Count(filepath.ToSlash(rel), "/") > 5 {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		if strings.ToLower(filepath.Ext(d.Name())) == ".java" {
			foundJava = true
			return fs.SkipAll
		}
		return nil
	})
	return foundJava
}

// Extract discovers all Java source files in root, excluding target/, build/,
// and .gradle/, classifies production/test/generated layers, extracts Java
// package names, and collects external dependency coordinates.
func (e *Extractor) Extract(ctx context.Context, root string, opts spi.ScopeOptions) (spi.BuildScope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return spi.BuildScope{}, err
	}
	if strings.TrimSpace(root) == "" {
		return spi.BuildScope{}, errors.New("scope/java: empty root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return spi.BuildScope{}, fmt.Errorf("scope/java: abs root: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	detectedBS := detectJavaBuildSystem(absRoot, e.BuildSystem())
	configID := opts.ConfigID
	if configID == "" {
		configID = detectedBS + "-default"
	}

	var relPaths []string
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
		if strings.ToLower(filepath.Ext(d.Name())) != ".java" {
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
		return spi.BuildScope{}, fmt.Errorf("scope/java: walk %s: %w", absRoot, err)
	}
	sort.Strings(relPaths)

	tcVer := e.detectJavacVersion(ctx, absRoot)
	scope := spi.BuildScope{
		Root:           absRoot,
		BuildSystem:    detectedBS,
		ConfigID:       configID,
		TargetTriple:   "jvm",
		ToolchainHash:  sha256Hex([]byte(tcVer)),
		Env:            copyStringMap(opts.Env),
		BuildTags:      append([]string(nil), opts.BuildTags...),
		OutsideModules: readJavaDependencies(absRoot),
	}

	var digestParts []string
	var entries []string
	for _, relSlash := range relPaths {
		absFile := filepath.Join(absRoot, filepath.FromSlash(relSlash))
		raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relSlash, safefs.DefaultMaxSourceFileBytes)
		if err != nil {
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				slog.Warn("scope/java: skipped unsafe or oversized file", "path", relSlash, "error", err)
			}
			continue
		}
		if len(raw) == 0 {
			continue
		}
		layer := classifyJavaLayer(relSlash, raw)
		if opts.SkipTests && layer == model.LayerTest {
			continue
		}
		pkg := ExtractJavaPackage(raw, relSlash)
		sha := sha256Hex(raw)
		scope.Files = append(scope.Files, spi.ScopedFile{
			Path:     relSlash,
			AbsPath:  absFile,
			Language: identity.LangJava,
			Package:  pkg,
			Layer:    layer,
			SHA256:   sha,
		})
		digestParts = append(digestParts, relSlash+":"+string(layer)+":"+sha)

		if layer == model.LayerProduction && isJavaEntryPoint(raw) {
			entries = append(entries, relSlash)
		}
	}

	if len(opts.EntryPoints) > 0 {
		scope.EntryPoints = append([]string(nil), opts.EntryPoints...)
	} else {
		scope.EntryPoints = entries
	}
	sort.Strings(scope.EntryPoints)
	scope.ScopeDigest = sha256Hex([]byte(strings.Join(digestParts, "|")))
	return scope, nil
}

// ExtractJavaPackage parses the `package ...;` declaration from content, or
// infers a dotted package name from standard Maven/Gradle source directories.
func ExtractJavaPackage(content []byte, relSlash string) string {
	if m := javaPkgRe.FindSubmatch(content); len(m) == 2 {
		return string(m[1])
	}
	p := filepath.ToSlash(filepath.Clean(relSlash))
	for _, marker := range []string{"src/main/java/", "src/test/java/", "src/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			sub := p[idx+len(marker):]
			dir := filepath.ToSlash(filepath.Dir(sub))
			if dir == "." || dir == "" {
				return "default"
			}
			return strings.ReplaceAll(dir, "/", ".")
		}
	}
	dir := filepath.ToSlash(filepath.Dir(p))
	if dir == "." || dir == "" {
		return "default"
	}
	return strings.ReplaceAll(dir, "/", ".")
}

func detectJavaBuildSystem(absRoot, fallback string) string {
	if fileExists(filepath.Join(absRoot, "build.gradle")) ||
		fileExists(filepath.Join(absRoot, "build.gradle.kts")) ||
		fileExists(filepath.Join(absRoot, "settings.gradle")) ||
		fileExists(filepath.Join(absRoot, "settings.gradle.kts")) {
		return "gradle"
	}
	if fileExists(filepath.Join(absRoot, "pom.xml")) {
		return "maven"
	}
	if fallback != "" {
		return fallback
	}
	return "gradle"
}

func shouldSkipDir(name string) bool {
	switch name {
	case "target", "build", ".gradle", ".git", "node_modules", ".idea", ".vscode", "out", "bin", ".mvn":
		return true
	}
	return false
}

func classifyJavaLayer(relSlash string, content []byte) model.Layer {
	low := strings.ToLower(relSlash)
	base := filepath.Base(low)

	if strings.Contains(low, "generated-sources") ||
		strings.Contains(low, "generated-test-sources") ||
		strings.HasPrefix(low, "generated/") ||
		strings.Contains(low, "/generated/") ||
		generatedAnRe.Match(content) {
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

	if strings.Contains(low, "/src/test/") ||
		strings.HasPrefix(low, "src/test/") ||
		strings.HasPrefix(low, "test/") ||
		strings.HasPrefix(low, "tests/") ||
		strings.Contains(low, "/tests/") ||
		strings.HasSuffix(base, "test.java") ||
		strings.HasSuffix(base, "tests.java") ||
		strings.HasSuffix(base, "it.java") {
		return model.LayerTest
	}
	return model.LayerProduction
}

func isJavaEntryPoint(content []byte) bool {
	s := string(content)
	return strings.Contains(s, "public static void main(") ||
		strings.Contains(s, "public static void main (") ||
		strings.Contains(s, "@SpringBootApplication")
}

type pomProject struct {
	Dependencies struct {
		List []struct {
			GroupID    string `xml:"groupId"`
			ArtifactID string `xml:"artifactId"`
			Version    string `xml:"version"`
		} `xml:"dependency"`
	} `xml:"dependencies"`
}

func readJavaDependencies(absRoot string) []spi.ExternalModule {
	seen := make(map[string]spi.ExternalModule)

	if raw, err := safefs.ReadRegularFileUnderRoot(absRoot, "pom.xml", safefs.DefaultMaxSourceFileBytes); err == nil {
		var pom pomProject
		if xml.Unmarshal(raw, &pom) == nil {
			for _, d := range pom.Dependencies.List {
				if d.GroupID == "" || d.ArtifactID == "" {
					continue
				}
				coord := strings.TrimSpace(d.GroupID) + ":" + strings.TrimSpace(d.ArtifactID)
				seen[coord] = spi.ExternalModule{
					Name:    coord,
					Version: strings.TrimSpace(d.Version),
				}
			}
		}
	}

	for _, gf := range []string{"build.gradle", "build.gradle.kts"} {
		if raw, err := safefs.ReadRegularFileUnderRoot(absRoot, gf, safefs.DefaultMaxSourceFileBytes); err == nil {
			for _, m := range gradleDepRe.FindAllStringSubmatch(string(raw), -1) {
				if len(m) >= 2 {
					coord := strings.TrimSpace(m[1])
					ver := ""
					if len(m) >= 3 {
						ver = strings.TrimSpace(m[2])
					}
					if _, exists := seen[coord]; !exists {
						seen[coord] = spi.ExternalModule{
							Name:    coord,
							Version: ver,
						}
					}
				}
			}
		}
	}

	out := make([]spi.ExternalModule, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// detectJavacVersion returns javac's version line. RepoRoot makes execguard
// skip a javac the repository ships and run the copy outside it, if any.
func detectJavacVersion(ctx context.Context, absRoot string) string {
	return NewExtractor().detectJavacVersion(ctx, absRoot)
}

func (e *Extractor) detectJavacVersion(ctx context.Context, absRoot string) string {
	res, err := e.effectiveRunner().Run(ctx, "javac", []string{"-version"}, execguard.Options{
		Dir:            absRoot,
		Timeout:        javaVersionTimeout,
		MaxOutputBytes: javaVersionMaxBytes,
		IsolatedHome:   true,
		ExtraEnv:       javaIsolatedEnv(),
		RepoRoot:       absRoot,
	})
	if err != nil || res.Truncated {
		return "fallback-walker"
	}
	if s := strings.TrimSpace(string(res.Stdout)); s != "" {
		return s
	}
	if s := strings.TrimSpace(string(res.Stderr)); s != "" {
		return s
	}
	return "fallback-walker"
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
