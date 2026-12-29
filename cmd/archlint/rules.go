package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	defaultMaxPkgFanOut = 15
	defaultMaxPkgLOC    = 4500
	defaultMaxFuncLines = 150
	defaultMaxFuncCyclo = 40
)

// Violation describes a single architectural fitness-function violation.
type Violation struct {
	RuleID   string `json:"rule_id"`
	Severity string `json:"severity"`
	Package  string `json:"package"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Detail   string `json:"detail"`
}

// PackageMetric records size and coupling metrics for a single Go package.
type PackageMetric struct {
	Package        string `json:"package"`
	Layer          string `json:"layer,omitempty"`
	NonTestLOC     int    `json:"non_test_loc"`
	InternalFanOut int    `json:"internal_fan_out"`
}

// Report is the structured output of an archlint run.
type Report struct {
	Module          string          `json:"module"`
	PackagesChecked int             `json:"packages_checked"`
	Violations      []Violation     `json:"violations"`
	Metrics         []PackageMetric `json:"metrics,omitempty"`
	Passed          bool            `json:"passed"`
}

// Config controls archlint execution and thresholds.
type Config struct {
	RootDir               string
	CheckMetrics          bool
	MaxPkgFanOut          int
	MaxPkgLOC             int
	MaxFuncLines          int
	MaxFuncCyclo          int
	EnforceNoTransitional bool
	JSONOutput            bool
	PacksDir              string
}

type importSite struct {
	path string
	file string
	line int
}

type loadedPkg struct {
	relPath string
	pkgPath string
	layer   string
	layerN  int
	raw     *packages.Package
	imports []importSite
	loc     int
	fanOut  int
}

var projectPackPathRe = regexp.MustCompile(`projects/[a-zA-Z]`)

// Run executes all architecture fitness rules (AF-01 through AF-09) against the
// Go module rooted at cfg.RootDir.
func Run(cfg Config) (*Report, error) {
	normCfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()
	loadCfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedSyntax |
			packages.NeedModule,
		Dir:   normCfg.RootDir,
		Fset:  fset,
		Tests: false,
	}
	if _, statErr := os.Stat(filepath.Join(normCfg.RootDir, "go.work")); os.IsNotExist(statErr) {
		loadCfg.Env = append(os.Environ(), "GOWORK=off")
	}

	pkgs, err := packages.Load(loadCfg, "./...")
	if err != nil {
		return nil, fmt.Errorf("load packages under %s: %w", normCfg.RootDir, err)
	}

	modPath := resolveModulePath(pkgs, normCfg.RootDir)
	if modPath == "" {
		return nil, fmt.Errorf("unable to determine Go module path under %s", normCfg.RootDir)
	}
	if len(pkgs) == 0 {
		af03Violations, af03Err := checkAF03(normCfg.RootDir)
		if af03Err != nil {
			return nil, af03Err
		}
		if len(af03Violations) > 0 {
			return &Report{
				Module:          modPath,
				PackagesChecked: 0,
				Violations:      af03Violations,
				Passed:          false,
			}, nil
		}
		return nil, fmt.Errorf("no Go packages found under %s", normCfg.RootDir)
	}

	loaded := make([]loadedPkg, 0, len(pkgs))
	for _, p := range pkgs {
		if p.PkgPath == "" {
			continue
		}
		if p.PkgPath != modPath && !strings.HasPrefix(p.PkgPath, modPath+"/") {
			continue
		}
		lp := buildLoadedPkg(normCfg.RootDir, modPath, fset, p)
		loaded = append(loaded, lp)
	}

	packNames, err := discoverPackNames(normCfg.PacksDir)
	if err != nil {
		return nil, err
	}

	report := &Report{
		Module:          modPath,
		PackagesChecked: len(loaded),
		Violations:      make([]Violation, 0),
		Metrics:         make([]PackageMetric, 0, len(loaded)),
	}

	for _, lp := range loaded {
		report.Metrics = append(report.Metrics, PackageMetric{
			Package:        lp.relPath,
			Layer:          lp.layer,
			NonTestLOC:     lp.loc,
			InternalFanOut: lp.fanOut,
		})
	}

	af03Violations, err := checkAF03(normCfg.RootDir)
	if err != nil {
		return nil, err
	}
	af06Violations, err := checkAF06(normCfg.RootDir, modPath, fset, loaded, normCfg)
	if err != nil {
		return nil, err
	}
	report.Violations = append(report.Violations, checkAF01(modPath, loaded, normCfg)...)
	report.Violations = append(report.Violations, checkAF02(modPath, loaded, normCfg)...)
	report.Violations = append(report.Violations, af03Violations...)
	report.Violations = append(report.Violations, checkAF04(modPath, loaded, normCfg)...)
	report.Violations = append(report.Violations, checkAF05(modPath, loaded)...)
	report.Violations = append(report.Violations, af06Violations...)
	report.Violations = append(report.Violations, checkAF07(normCfg.RootDir, fset, loaded, packNames, normCfg)...)
	report.Violations = append(report.Violations, checkAF08(normCfg.RootDir, loaded)...)
	report.Violations = append(report.Violations, checkEngineBoundaries(modPath, loaded)...)

	sort.Slice(report.Metrics, func(i, j int) bool {
		return report.Metrics[i].Package < report.Metrics[j].Package
	})
	sort.Slice(report.Violations, func(i, j int) bool {
		a, b := report.Violations[i], report.Violations[j]
		if a.RuleID != b.RuleID {
			return a.RuleID < b.RuleID
		}
		if a.Package != b.Package {
			return a.Package < b.Package
		}
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Detail < b.Detail
	})

	report.Passed = len(report.Violations) == 0
	return report, nil
}

func normalizeConfig(cfg Config) (Config, error) {
	if cfg.RootDir == "" {
		cfg.RootDir = "."
	}
	absRoot, err := filepath.Abs(cfg.RootDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve root dir %q: %w", cfg.RootDir, err)
	}
	cfg.RootDir = absRoot

	if cfg.MaxPkgFanOut <= 0 {
		cfg.MaxPkgFanOut = defaultMaxPkgFanOut
	}
	if cfg.MaxPkgLOC <= 0 {
		cfg.MaxPkgLOC = defaultMaxPkgLOC
	}
	if cfg.MaxFuncLines <= 0 {
		cfg.MaxFuncLines = defaultMaxFuncLines
	}
	if cfg.MaxFuncCyclo <= 0 {
		cfg.MaxFuncCyclo = defaultMaxFuncCyclo
	}
	if cfg.PacksDir == "" {
		cfg.PacksDir = filepath.Join(absRoot, "projects")
	} else if !filepath.IsAbs(cfg.PacksDir) {
		cfg.PacksDir = filepath.Join(absRoot, cfg.PacksDir)
	}
	return cfg, nil
}

func resolveModulePath(pkgs []*packages.Package, rootDir string) string {
	for _, p := range pkgs {
		if p.Module != nil && p.Module.Path != "" {
			return p.Module.Path
		}
	}
	data, err := os.ReadFile(filepath.Join(rootDir, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return fields[1]
		}
	}
	return ""
}

func buildLoadedPkg(rootDir, modPath string, fset *token.FileSet, p *packages.Package) loadedPkg {
	rel := toRelPkg(modPath, p.PkgPath)
	layer, layerN := classifyLayer(rel)

	var sites []importSite
	seenImports := make(map[string]bool)
	loc := 0

	for _, f := range p.Syntax {
		if tf := fset.File(f.Pos()); tf != nil {
			loc += tf.LineCount()
		}
		for _, imp := range f.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			pos := fset.Position(imp.Pos())
			relFile := toRelFile(rootDir, pos.Filename)
			site := importSite{path: impPath, file: relFile, line: pos.Line}
			sites = append(sites, site)
			seenImports[impPath] = true
		}
	}

	// Fallback if Syntax was not populated for any import recorded by go list.
	for impPath := range p.Imports {
		if !seenImports[impPath] {
			sites = append(sites, importSite{path: impPath})
			seenImports[impPath] = true
		}
	}

	internalSet := make(map[string]bool)
	for impPath := range seenImports {
		if impPath == modPath || strings.HasPrefix(impPath, modPath+"/") {
			internalSet[impPath] = true
		}
	}

	return loadedPkg{
		relPath: rel,
		pkgPath: p.PkgPath,
		layer:   layer,
		layerN:  layerN,
		raw:     p,
		imports: sites,
		loc:     loc,
		fanOut:  len(internalSet),
	}
}

func toRelPkg(modPath, pkgPath string) string {
	if pkgPath == modPath {
		return "."
	}
	return strings.TrimPrefix(pkgPath, modPath+"/")
}

func toRelFile(rootDir, absFile string) string {
	if absFile == "" {
		return ""
	}
	rel, err := filepath.Rel(rootDir, absFile)
	if err != nil {
		return filepath.ToSlash(absFile)
	}
	return filepath.ToSlash(rel)
}

func matchPattern(relPkg, pattern string) bool {
	if strings.HasSuffix(pattern, "/*") {
		base := strings.TrimSuffix(pattern, "/*")
		return relPkg == base || strings.HasPrefix(relPkg, base+"/")
	}
	return relPkg == pattern
}

func matchAny(relPkg string, patterns []string) bool {
	for _, pat := range patterns {
		if matchPattern(relPkg, pat) {
			return true
		}
	}
	return false
}

var layerDefs = []struct {
	name     string
	num      int
	patterns []string
}{
	{
		name: "L0",
		num:  0,
		patterns: []string{
			"pkg/model",
			"pkg/identity",
			"pkg/spi",
			"pkg/trigram",
			"pkg/security/*",
			"pkg/wire",
			"pkg/bm25",
			"pkg/retrieval/*",
			"pkg/sourcepath",
			"pkg/mcp",
			"pkg/system/*",
		},
	},
	{
		name: "L1",
		num:  1,
		patterns: []string{
			"pkg/store/*",
			"pkg/vector/ollama",
			"internal/storage/*",
		},
	},
	{
		name: "L2",
		num:  2,
		patterns: []string{
			"pkg/scope/*",
			"pkg/frontend/*",
			"pkg/analysis/*",
			"pkg/graph",
			"pkg/vector/*",
			"internal/core/*",
			"internal/scope/*",
			"internal/frontends/*",
			"internal/analysis/*",
		},
	},
	{
		name: "L3",
		num:  3,
		patterns: []string{
			"pkg/ontology/*",
			"pkg/ext/*",
			"pkg/governance/*",
			"pkg/cks/*",
			"internal/knowledge",
			"internal/retrieval/*",
			"internal/v2build",
		},
	},
	{
		name: "L4",
		num:  4,
		patterns: []string{
			"cmd/*",
			"pkg/mcpserver",
			"pkg/viewerapi",
			"internal/mcp/*",
		},
	},
}

func classifyLayer(relPkg string) (string, int) {
	for _, ld := range layerDefs {
		if matchAny(relPkg, ld.patterns) {
			return ld.name, ld.num
		}
	}
	return "", -1
}

// checkAF01 enforces pkg/ ↛ internal/ (with explicit transitional baseline
// only when EnforceNoTransitional is false).
func checkAF01(modPath string, pkgs []loadedPkg, cfg Config) []Violation {
	var out []Violation
	for _, lp := range pkgs {
		if !matchPattern(lp.relPath, "pkg/*") {
			continue
		}
		for _, imp := range lp.imports {
			if !strings.HasPrefix(imp.path, modPath+"/") {
				continue
			}
			target := toRelPkg(modPath, imp.path)
			if !matchPattern(target, "internal/*") {
				continue
			}
			if !cfg.EnforceNoTransitional && isAF01Transitional(lp.relPath, target) {
				continue
			}
			out = append(out, Violation{
				RuleID:   "AF-01",
				Severity: "error",
				Package:  lp.relPath,
				File:     imp.file,
				Line:     imp.line,
				Detail:   fmt.Sprintf("pkg/ package %s must not import internal/ package %s", lp.relPath, target),
			})
		}
	}
	return out
}

// checkAF02 enforces the strict 5-layer DAG (L0..L4), scope ↛ frontend, and
// cycle-freedom via Tarjan SCC across all loaded module packages.
func checkAF02(modPath string, pkgs []loadedPkg, cfg Config) []Violation {
	var out []Violation
	byRel := make(map[string]loadedPkg, len(pkgs))
	for _, lp := range pkgs {
		byRel[lp.relPath] = lp
	}

	for _, lp := range pkgs {
		isScopePkg := matchAny(lp.relPath, []string{"pkg/scope/*", "internal/scope/*"})
		for _, imp := range lp.imports {
			if !strings.HasPrefix(imp.path, modPath+"/") {
				continue
			}
			targetRel := toRelPkg(modPath, imp.path)

			// Intra-L2 rule: scope packages must not import frontend packages.
			if isScopePkg && matchAny(targetRel, []string{"pkg/frontend/*", "internal/frontends/*"}) {
				if cfg.EnforceNoTransitional || !isAF02Transitional(lp.relPath, targetRel) {
					out = append(out, Violation{
						RuleID:   "AF-02",
						Severity: "error",
						Package:  lp.relPath,
						File:     imp.file,
						Line:     imp.line,
						Detail:   fmt.Sprintf("scope package %s must not import frontend package %s", lp.relPath, targetRel),
					})
				}
			}

			if lp.layerN < 0 {
				continue
			}
			targetPkg, ok := byRel[targetRel]
			var targetLayer string
			var targetN int
			if ok {
				targetLayer = targetPkg.layer
				targetN = targetPkg.layerN
			} else {
				targetLayer, targetN = classifyLayer(targetRel)
			}
			if targetN < 0 {
				continue
			}
			if lp.layerN < targetN {
				if !cfg.EnforceNoTransitional && isAF02Transitional(lp.relPath, targetRel) {
					continue
				}
				out = append(out, Violation{
					RuleID:   "AF-02",
					Severity: "error",
					Package:  lp.relPath,
					File:     imp.file,
					Line:     imp.line,
					Detail:   fmt.Sprintf("layer inversion: %s (%s) must not import %s (%s)", lp.relPath, lp.layer, targetRel, targetLayer),
				})
			}
		}
	}

	out = append(out, checkImportCyclesTarjan(modPath, pkgs)...)
	return out
}

func checkImportCyclesTarjan(modPath string, pkgs []loadedPkg) []Violation {
	adj := make(map[string][]string, len(pkgs))
	nodes := make([]string, 0, len(pkgs))
	inModule := make(map[string]bool, len(pkgs))
	for _, lp := range pkgs {
		inModule[lp.relPath] = true
		nodes = append(nodes, lp.relPath)
	}
	sort.Strings(nodes)

	for _, lp := range pkgs {
		seen := make(map[string]bool)
		var edges []string
		for _, imp := range lp.imports {
			if !strings.HasPrefix(imp.path, modPath+"/") {
				continue
			}
			target := toRelPkg(modPath, imp.path)
			if !inModule[target] || seen[target] {
				continue
			}
			seen[target] = true
			edges = append(edges, target)
		}
		sort.Strings(edges)
		adj[lp.relPath] = edges
	}

	index := 0
	indices := make(map[string]int, len(nodes))
	lowlink := make(map[string]int, len(nodes))
	onStack := make(map[string]bool, len(nodes))
	var stack []string
	var sccs [][]string

	var strongConnect func(v string)
	strongConnect = func(v string) {
		index++
		indices[v] = index
		lowlink[v] = index
		stack = append(stack, v)
		onStack[v] = true

		for _, w := range adj[v] {
			if indices[w] == 0 {
				strongConnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] {
				if indices[w] < lowlink[v] {
					lowlink[v] = indices[w]
				}
			}
		}

		if lowlink[v] == indices[v] {
			var scc []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				scc = append(scc, w)
				if w == v {
					break
				}
			}
			sccs = append(sccs, scc)
		}
	}

	for _, n := range nodes {
		if indices[n] == 0 {
			strongConnect(n)
		}
	}

	var out []Violation
	for _, scc := range sccs {
		hasSelfLoop := false
		if len(scc) == 1 {
			for _, w := range adj[scc[0]] {
				if w == scc[0] {
					hasSelfLoop = true
					break
				}
			}
		}
		if len(scc) > 1 || hasSelfLoop {
			sort.Strings(scc)
			out = append(out, Violation{
				RuleID:   "AF-02",
				Severity: "error",
				Package:  scc[0],
				Detail:   fmt.Sprintf("package import cycle detected in SCC: [%s]", strings.Join(scc, ", ")),
			})
		}
	}
	return out
}

// checkAF03 enforces Pure-Go Core (no import "C") for L0 and pure-Go v2 packages.
// It walks the module directory directly with parser.ImportsOnly so `import "C"`
// is caught regardless of whether CGO_ENABLED=0 (where go list excludes cgo-only
// packages) or CGO_ENABLED=1 (where cgo rewrites `import "C"` in CompiledGoFiles).
func checkAF03(rootDir string) ([]Violation, error) {
	pureGoPatterns := []string{
		"pkg/security/*",
		"pkg/graph",
		"pkg/vector",
		"pkg/store/*",
		"pkg/analysis/*",
		"pkg/scope/*",
		"pkg/frontend/*",
		"pkg/cks/*",
		"pkg/ontology/*",
		"pkg/governance/*",
		"pkg/ext/*",
	}
	var out []Violation
	cgoFset := token.NewFileSet()

	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if path != rootDir && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		relDir, err := filepath.Rel(rootDir, filepath.Dir(path))
		if err != nil {
			return nil
		}
		relPkg := filepath.ToSlash(relDir)
		layer, _ := classifyLayer(relPkg)
		if layer != "L0" && !matchAny(relPkg, pureGoPatterns) {
			return nil
		}

		af, err := parser.ParseFile(cgoFset, path, nil, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		for _, imp := range af.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil || impPath != "C" {
				continue
			}
			pos := cgoFset.Position(imp.Pos())
			out = append(out, Violation{
				RuleID:   "AF-03",
				Severity: "error",
				Package:  relPkg,
				File:     toRelFile(rootDir, pos.Filename),
				Line:     pos.Line,
				Detail:   fmt.Sprintf("pure-Go core package %s must not import \"C\"", relPkg),
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s for AF-03: %w", rootDir, err)
	}
	return out, nil
}

// checkAF04 enforces v2/SDK packages must not import legacy v1 engine
// internals (internal/graph/*, internal/vector/*, internal/system/*).
func checkAF04(modPath string, pkgs []loadedPkg, cfg Config) []Violation {
	v2SourcePatterns := []string{
		"pkg/security/*",
		"pkg/model",
		"pkg/identity",
		"pkg/spi",
		"pkg/wire",
		"pkg/retrieval/*",
		"pkg/scope/*",
		"pkg/frontend/*",
		"pkg/cks/*",
		"pkg/ontology/*",
		"pkg/ext/*",
		"pkg/governance/*",
		"pkg/store/*",
		"internal/storage/*",
		"internal/core/*",
		"internal/frontends/*",
		"internal/scope/*",
		"internal/knowledge",
		"internal/retrieval/*",
		"internal/mcp/*",
		"internal/v2build",
	}
	legacyV1Patterns := []string{
		"internal/graph/*",
		"internal/vector/*",
		"internal/system/*",
	}

	var out []Violation
	for _, lp := range pkgs {
		if !matchAny(lp.relPath, v2SourcePatterns) {
			continue
		}
		for _, imp := range lp.imports {
			if !strings.HasPrefix(imp.path, modPath+"/") {
				continue
			}
			target := toRelPkg(modPath, imp.path)
			if !matchAny(target, legacyV1Patterns) {
				continue
			}
			if !cfg.EnforceNoTransitional && isAF04Transitional(lp.relPath, target) {
				continue
			}
			out = append(out, Violation{
				RuleID:   "AF-04",
				Severity: "error",
				Package:  lp.relPath,
				File:     imp.file,
				Line:     imp.line,
				Detail:   fmt.Sprintf("v2/SDK package %s must not import legacy v1 package %s", lp.relPath, target),
			})
		}
	}
	return out
}

// checkAF05 enforces that L2 packages must not import ontology, rpcplugin, or LLM SDKs.
func checkAF05(modPath string, pkgs []loadedPkg) []Violation {
	l2CheckPatterns := []string{
		"pkg/graph",
		"pkg/graph/*",
		"pkg/vector",
		"pkg/vector/*",
		"pkg/frontend/*",
		"pkg/scope/*",
		"pkg/analysis/*",
		"internal/core/*",
		"internal/frontends/*",
		"internal/scope/*",
		"internal/analysis/*",
		"internal/v2build",
	}

	var out []Violation
	for _, lp := range pkgs {
		if !matchAny(lp.relPath, l2CheckPatterns) {
			continue
		}
		for _, imp := range lp.imports {
			if strings.HasPrefix(imp.path, modPath+"/") {
				target := toRelPkg(modPath, imp.path)
				if matchAny(target, []string{"pkg/ontology/*", "pkg/ext/rpcplugin/*"}) {
					out = append(out, Violation{
						RuleID:   "AF-05",
						Severity: "error",
						Package:  lp.relPath,
						File:     imp.file,
						Line:     imp.line,
						Detail:   fmt.Sprintf("L2 package %s must not import %s", lp.relPath, target),
					})
				}
				continue
			}
			if isForbiddenLLMSDK(imp.path) {
				out = append(out, Violation{
					RuleID:   "AF-05",
					Severity: "error",
					Package:  lp.relPath,
					File:     imp.file,
					Line:     imp.line,
					Detail:   fmt.Sprintf("L2 package %s must not import LLM SDK %s", lp.relPath, imp.path),
				})
			}
		}
	}
	return out
}

func isForbiddenLLMSDK(importPath string) bool {
	lower := strings.ToLower(importPath)
	segments := strings.Split(lower, "/")
	for _, seg := range segments {
		if seg == "openai" || seg == "anthropic" || seg == "genai" {
			return true
		}
		if strings.Contains(seg, "openai") || strings.Contains(seg, "anthropic") {
			return true
		}
	}
	return false
}

// checkAF06 gates NonTestLOC and InternalFanOut on pkg/* and internal/* packages,
// and function length/cyclomatic complexity across pkg/*, internal/*, and cmd/*,
// when CheckMetrics is enabled.
func checkAF06(
	rootDir, modPath string,
	fset *token.FileSet,
	pkgs []loadedPkg,
	cfg Config,
) ([]Violation, error) {
	if !cfg.CheckMetrics {
		return nil, nil
	}
	baseline, funcCeilings, err := loadRatchetBaseline(rootDir, modPath)
	if err != nil {
		return nil, err
	}
	out := checkAF06Packages(pkgs, cfg, baseline.InternalPackages)
	out = append(out, checkAF06Functions(rootDir, fset, pkgs, cfg, funcCeilings)...)
	return out, nil
}

func checkAF06Packages(
	pkgs []loadedPkg,
	cfg Config,
	internalPkgRatchetCeiling map[string]pkgRatchetCeiling,
) []Violation {
	var out []Violation
	for _, lp := range pkgs {
		isPkg := matchPattern(lp.relPath, "pkg/*")
		isInternal := matchPattern(lp.relPath, "internal/*")
		if !isPkg && !isInternal {
			continue
		}
		if isPkg && !cfg.EnforceNoTransitional && isAF06Transitional(lp.relPath) {
			continue
		}

		maxFanOut := cfg.MaxPkgFanOut
		maxLOC := cfg.MaxPkgLOC
		fanOutLabel := "limit"
		locLabel := "limit"
		if isInternal {
			if ceiling, ok := internalPkgRatchetCeiling[lp.relPath]; ok {
				if ceiling.MaxFanOut > 0 {
					maxFanOut = ceiling.MaxFanOut
					fanOutLabel = "ratchet ceiling"
				}
				if ceiling.MaxLOC > 0 {
					maxLOC = ceiling.MaxLOC
					locLabel = "ratchet ceiling"
				}
			}
		}

		if lp.fanOut > maxFanOut {
			out = append(out, Violation{
				RuleID:   "AF-06",
				Severity: "error",
				Package:  lp.relPath,
				Detail:   fmt.Sprintf("package %s internal fan-out %d exceeds %s %d", lp.relPath, lp.fanOut, fanOutLabel, maxFanOut),
			})
		}
		if lp.loc > maxLOC {
			out = append(out, Violation{
				RuleID:   "AF-06",
				Severity: "error",
				Package:  lp.relPath,
				Detail:   fmt.Sprintf("package %s non-test LOC %d exceeds %s %d", lp.relPath, lp.loc, locLabel, maxLOC),
			})
		}
	}
	return out
}

func checkAF06Functions(
	rootDir string,
	fset *token.FileSet,
	pkgs []loadedPkg,
	cfg Config,
	funcCeilings map[string]funcRatchetCeiling,
) []Violation {
	var out []Violation
	for _, lp := range pkgs {
		if !matchAny(lp.relPath, []string{"pkg/*", "internal/*", "cmd/*"}) {
			continue
		}
		if lp.raw == nil {
			continue
		}
		for _, f := range lp.raw.Syntax {
			if f == nil {
				continue
			}
			relFile := toRelFile(rootDir, fset.Position(f.Pos()).Filename)
			if strings.HasSuffix(relFile, "_test.go") {
				continue
			}
			out = append(out, checkFileFunctions(lp.relPath, relFile, fset, f, cfg, funcCeilings)...)
		}
	}
	return out
}

func checkFileFunctions(
	relPkg, relFile string,
	fset *token.FileSet,
	f *ast.File,
	cfg Config,
	funcCeilings map[string]funcRatchetCeiling,
) []Violation {
	var out []Violation
	counts := make(map[string]int)
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := formatFuncName(fn)
		key := funcBaselineKey(relFile, name, counts)
		startLine := fset.Position(fn.Pos()).Line
		endLine := fset.Position(fn.End()).Line
		lines := endLine - startLine + 1
		cyclo := calcFuncCyclo(fn)

		maxLines := cfg.MaxFuncLines
		maxCyclo := cfg.MaxFuncCyclo
		linesLabel := "limit"
		cycloLabel := "limit"
		if ceiling, baselined := funcCeilings[key]; baselined {
			if ceiling.MaxLines > 0 {
				maxLines = ceiling.MaxLines
				linesLabel = "ratchet ceiling"
			}
			if ceiling.MaxCyclo > 0 {
				maxCyclo = ceiling.MaxCyclo
				cycloLabel = "ratchet ceiling"
			}
		}

		if lines > maxLines {
			out = append(out, Violation{
				RuleID:   "AF-06",
				Severity: "error",
				Package:  relPkg,
				File:     relFile,
				Line:     startLine,
				Detail:   fmt.Sprintf("function %s length %d lines exceeds %s %d", name, lines, linesLabel, maxLines),
			})
		}
		if cyclo > maxCyclo {
			out = append(out, Violation{
				RuleID:   "AF-06",
				Severity: "error",
				Package:  relPkg,
				File:     relFile,
				Line:     startLine,
				Detail:   fmt.Sprintf("function %s cyclomatic complexity %d exceeds %s %d", name, cyclo, cycloLabel, maxCyclo),
			})
		}
	}
	return out
}

func discoverPackNames(packsDir string) ([]string, error) {
	entries, err := os.ReadDir(packsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read packs directory %s: %w", packsDir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		names = append(names, strings.ToLower(e.Name()))
	}
	sort.Strings(names)
	return names, nil
}

// checkAF07 walks AST string literals in non-test files under cmd, internal, pkg
// (skipping import specs) to prevent hardcoded project pack paths or names.
func checkAF07(rootDir string, fset *token.FileSet, pkgs []loadedPkg, packNames []string, cfg Config) []Violation {
	var out []Violation
	for _, lp := range pkgs {
		if !matchAny(lp.relPath, []string{"cmd/*", "internal/*", "pkg/*"}) {
			continue
		}
		for _, f := range lp.raw.Syntax {
			if f == nil {
				continue
			}
			filePos := fset.Position(f.Pos())
			relFile := toRelFile(rootDir, filePos.Filename)
			if strings.HasSuffix(relFile, "_test.go") {
				continue
			}
			if isAF07Exempt(relFile, cfg.EnforceNoTransitional) {
				continue
			}

			ast.Inspect(f, func(n ast.Node) bool {
				if n == nil {
					return false
				}
				if _, isImp := n.(*ast.ImportSpec); isImp {
					return false
				}
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					val = lit.Value
				}
				pos := fset.Position(lit.Pos())
				if projectPackPathRe.MatchString(val) {
					out = append(out, Violation{
						RuleID:   "AF-07",
						Severity: "error",
						Package:  lp.relPath,
						File:     toRelFile(rootDir, pos.Filename),
						Line:     pos.Line,
						Detail:   fmt.Sprintf("string literal %q references a specific project pack path", val),
					})
					return true
				}
				lowerVal := strings.ToLower(val)
				for _, pack := range packNames {
					if strings.Contains(lowerVal, pack) {
						out = append(out, Violation{
							RuleID:   "AF-07",
							Severity: "error",
							Package:  lp.relPath,
							File:     toRelFile(rootDir, pos.Filename),
							Line:     pos.Line,
							Detail:   fmt.Sprintf("user-visible string literal %q names project pack %q", val, pack),
						})
						break
					}
				}
				return true
			})
		}
	}
	return out
}

// checkAF08 forbids CGO SQLite drivers across all module packages (cmd/...,
// pkg/..., internal/...) and in go.mod.
func checkAF08(rootDir string, pkgs []loadedPkg) []Violation {
	var out []Violation
	for _, lp := range pkgs {
		for _, imp := range lp.imports {
			if isForbiddenCGOSQLiteImport(imp.path) {
				out = append(out, Violation{
					RuleID:   "AF-08",
					Severity: "error",
					Package:  lp.relPath,
					File:     imp.file,
					Line:     imp.line,
					Detail:   fmt.Sprintf("pure-Go package %s must not import CGO SQLite driver %s", lp.relPath, imp.path),
				})
			}
		}
	}

	goModPath := filepath.Join(rootDir, "go.mod")
	if data, err := os.ReadFile(goModPath); err == nil {
		for i, rawLine := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			if idx := strings.Index(line, "//"); idx >= 0 {
				line = strings.TrimSpace(line[:idx])
			}
			for _, mod := range []string{
				"github.com/mattn/go-sqlite3",
				"github.com/asg017/sqlite-vec-go-bindings",
			} {
				if strings.Contains(line, mod) {
					out = append(out, Violation{
						RuleID:   "AF-08",
						Severity: "error",
						Package:  ".",
						File:     "go.mod",
						Line:     i + 1,
						Detail:   fmt.Sprintf("go.mod must not require CGO SQLite driver %s", mod),
					})
				}
			}
		}
	}

	return out
}

func isForbiddenCGOSQLiteImport(impPath string) bool {
	return impPath == "github.com/mattn/go-sqlite3" ||
		impPath == "github.com/asg017/sqlite-vec-go-bindings" ||
		strings.HasPrefix(impPath, "github.com/asg017/sqlite-vec-go-bindings/")
}

// checkEngineBoundaries subsumes scripts/check-boundaries.sh cross-engine
// isolation rules (AF-09).
func checkEngineBoundaries(modPath string, pkgs []loadedPkg) []Violation {
	type boundaryRule struct {
		sources   []string
		forbidden []string
	}
	rules := []boundaryRule{
		{
			sources:   []string{"internal/setup", "internal/buildscope", "cmd/buildscope", "cmd/cks/filelistcli", "cmd/cks/evalgatecli"},
			forbidden: []string{"internal/graph/*", "internal/vector/*", "internal/system/*"},
		},
		{
			sources:   []string{"internal/graph/*", "graph/*", "cmd/graph"},
			forbidden: []string{"internal/vector/*", "internal/system/*"},
		},
		{
			sources:   []string{"internal/vector/*", "vector/*", "cmd/vector"},
			forbidden: []string{"internal/graph/*", "internal/system/*"},
		},
		{
			sources:   []string{"internal/system/*", "system/*", "cmd/cks", "cmd/cks/*"},
			forbidden: []string{"internal/graph/*", "internal/vector/*"},
		},
	}

	var out []Violation
	for _, lp := range pkgs {
		for _, rule := range rules {
			if !matchAny(lp.relPath, rule.sources) {
				continue
			}
			for _, imp := range lp.imports {
				if !strings.HasPrefix(imp.path, modPath+"/") {
					continue
				}
				target := toRelPkg(modPath, imp.path)
				if matchAny(target, rule.forbidden) {
					out = append(out, Violation{
						RuleID:   "AF-09",
						Severity: "error",
						Package:  lp.relPath,
						File:     imp.file,
						Line:     imp.line,
						Detail:   fmt.Sprintf("engine boundary violation: %s must not import %s", lp.relPath, target),
					})
				}
			}
		}
	}
	return out
}
