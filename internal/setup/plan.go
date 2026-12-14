// Package setup turns the knowledge-setup sequence — build the unified
// graph_v2.db with `cks build`, then verify it and stamp its manifest — into a
// typed, machine-runnable plan. It replaces the per-project shell scripts that
// used to encode this sequence with hardcoded paths.
//
// The engine is driven through its CLI as a subprocess (the same execution
// model the fused server's index tool has always used): build failures stay
// isolated from the calling process, and cancellation is a process kill. The
// package deliberately imports no engine internals — the CLI flags used here
// are the compatibility contract, and the boundary check enforces the
// isolation. The cmd/cks plan contract test checks every planned argv against
// the command tree the cks binary registers.
package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Options parameterizes one knowledge-setup plan.
type Options struct {
	// Engine selects the dataset architecture. "" and "v2" select the unified
	// single-DB graph_v2.db with embedded knowledge and Git DAG, the only
	// engine; "v1" (separate graph/ + vector/ directories) was removed and is
	// rejected with ErrEngineRemoved.
	Engine string
	// MaxGitCommits bounds Git history DAG ingestion in v2 mode (0 = engine default, 200).
	MaxGitCommits int
	// ExternalOrigins are selected local pack roots retained under distinct
	// origin IDs. They never enter the engine's source tree.
	ExternalOrigins []CaptureOrigin
	// RetainedCorporaPrepared prevents regeneration after the snapshot is pinned.
	RetainedCorporaPrepared bool
	// KnowledgeInputs are verified local overlay and selected pack roots.
	// Their bytes contribute to the build recipe and are checked again before
	// promotion. Paths are resolved before this options struct is used.
	KnowledgeInputs []KnowledgeInput
	// ProjectID is assigned once by cks init. Legacy configs may omit it;
	// those builds remain unpinned until explicitly reinitialized.
	ProjectID            string
	SnapshotID           string
	DatasetID            string
	FileManifestDigest   string
	CapturePolicyDigest  string
	SourceMode           string
	MaxGitHistoryBytes   int64
	MaxCaptureFiles      int
	MaxCaptureFileBytes  int64
	MaxCaptureTotalBytes int64
	BuildTimeout         time.Duration
	MinFreeBytes         int64
	LogicalSrcRoot       string
	// Src is the source tree to index. Required.
	Src string
	// Out is the dataset root; the build writes Out/graph_v2.db and
	// Out/v2-manifest.json. Required.
	Out string

	// GraphBin is the ckg companion binary. The plan does not run it, but v2
	// dataset recipes have always pinned its bytes, so it stays in the input
	// digest (ConfiguredInputDigest) and keeps existing dataset IDs stable.
	GraphBin string

	// PolicyFile and SecurityPatternFile were enrichment inputs of the removed
	// v1 graph build. The v2 build does not read them; their bytes are still
	// pinned in the input digest, and with DomainKnowledge set the plan checks
	// PolicyFile against the entries (policy-fresh).
	PolicyFile          string
	SecurityPatternFile string

	// Embedding knobs (optional). Embedder "" selects ollama (see
	// NormalizeV2Embedder); ModelName and OllamaURL apply to ollama only.
	Embedder  string
	ModelName string
	EmbedDim  int
	OllamaURL string
	// QueryPrefixPolicy, VectorBuildSources and VectorPolicy were inputs of
	// the removed v1 vector build. The v2 build does not read them; their
	// bytes (where they name files) are still pinned in the input digest.
	QueryPrefixPolicy  string
	VectorBuildSources string
	VectorPolicy       string
	// SemanticCorpus is a separately rendered, reviewed Markdown corpus.
	// Pinned builds retain it as a document origin beside the source.
	SemanticCorpus string
	// DocumentCorpora are explicitly selected ordinary Markdown roots. Unlike
	// SemanticCorpus, they do not claim reviewed semantic projection status.
	// Pinned builds retain them as document origins beside the source.
	DocumentCorpora []string

	// SkipVector builds only the structural graph (`cks build --mode=ckg`),
	// with no embedder calls.
	SkipVector bool

	// FilelistConfig is an optional build profile (a pack's filelist.yaml).
	// When set, the plan first writes Out/build-scope.json with
	// `cks filelist` and passes it to `cks build` via `--scope-file`,
	// alongside any BuildOptions.Tags (as `--build-tags`).
	FilelistConfig string
	// BuildOptions are the options of the build this dataset follows. Only
	// Tags is supported by the v2 build; the target and binary options were
	// consumed by the removed v1 scope extraction and are rejected by
	// CheckSupported.
	BuildOptions BuildOptions

	// DomainKnowledge is a project's domain-knowledge directory (project.yaml,
	// subsystems.yaml, entries/). Pinned builds render its embedding corpus
	// into DerivedDir with `cks domain export` (PrepareRetainedCorpora) and
	// retain it as a document origin; the entries are pinned in the input
	// digest.
	DomainKnowledge string
	// DerivedDir is where the domain artifacts land. Empty defaults to
	// "generated" beside the domain-knowledge directory.
	DerivedDir string
	// CodeRoot is the working tree the project's authoritative_docs resolve
	// against. Unset is only viable for a project that declares none — the
	// export step fails rather than shipping a corpus without them.
	CodeRoot string
	// GlossaryFile is the committed alias glossary rendered from the same
	// entries. The fused server reads it at query time, so the build does not
	// consume it; its bytes are pinned in the input digest, and with
	// DomainKnowledge set the plan checks it against the entries
	// (glossary-fresh).
	GlossaryFile string
	// FlowCorpus is a curated flow-corpus JSONL. Pinned builds retain its
	// directory as a document origin.
	FlowCorpus string
	// CksBin is the cks binary that runs every planned step (`cks build`,
	// `cks filelist`, `cks domain export`). Empty falls back to "cks" on PATH.
	CksBin string
}

// BuildOptions are per-run build options. The v2 build applies Tags (as
// --build-tags). GOOS, GOARCH, CGO and Binaries remain so that CheckSupported
// can reject them by name and the input digest keeps its format.
type BuildOptions struct {
	GOOS, GOARCH string
	CGO          string // "0", "1" or "" (the profile's)
	Tags         []string
	TagsSet      bool // Tags replaces the profile's tags, even when empty
	// Binaries are built binaries the scope is checked against.
	Binaries []string
}

// set reports whether any option changes the extracted scope.
func (b BuildOptions) set() bool {
	return b.GOOS != "" || b.GOARCH != "" || b.CGO != "" || b.TagsSet
}

type KnowledgeInput struct {
	Role string
	Path string
}

// IsV2 reports whether the options select the unified CKS v2 single-DB
// engine. Every valid selector does, including the empty default; only an
// invalid or removed engine reports false.
func (o Options) IsV2() bool {
	engine, err := NormalizeEngine(o.Engine)
	return err == nil && engine == EngineV2
}

// NormalizeSrc canonicalizes o.Src to an absolute path when non-empty.
func (o *Options) NormalizeSrc() error {
	if o.Src == "" {
		return nil
	}
	abs, err := filepath.Abs(o.Src)
	if err != nil {
		return fmt.Errorf("resolve source path %q: %w", o.Src, err)
	}
	o.Src = abs
	return nil
}

// CheckSupported rejects options the v2 build cannot honor: an invalid or
// removed engine, and the build-target options that only the removed v1
// scope extraction (`ckg scope`) consumed. Callers run it before any source
// capture so an unsupported request fails before work starts.
func (o Options) CheckSupported() error {
	if _, err := NormalizeEngine(o.Engine); err != nil {
		return err
	}
	b := o.BuildOptions
	if b.GOOS != "" || b.GOARCH != "" || b.CGO != "" || len(b.Binaries) > 0 {
		return fmt.Errorf("setup: build target options (goos, goarch, cgo, binary) were consumed only by the removed v1 scope extraction; the v2 build applies build tags only")
	}
	return nil
}

// V2DBPath returns the unified CKS v2 SQLite database path (<Out>/graph_v2.db).
func (o Options) V2DBPath() string { return filepath.Join(o.Out, V2DBFilename) }

// ScopePath is where the extracted build scope lands when FilelistConfig is
// set — inside the dataset, next to graph_v2.db, so the scope and the profile
// it was extracted with travel with the data.
func (o Options) ScopePath() string { return filepath.Join(o.Out, "build-scope.json") }

// derivedRoot is where the domain artifacts land. They are project-level, not
// source-tree-level: the same entries describe every checkout of the project,
// so they sit beside the pack rather than inside one dataset. (The build-scope
// list is the opposite — it comes from one tree's build closure, so it lives
// in the dataset.)
func (o Options) derivedRoot() string {
	if o.DerivedDir != "" {
		return o.DerivedDir
	}
	return filepath.Join(filepath.Dir(o.DomainKnowledge), "generated")
}

// DomainCorpusDir is the rendered embedding corpus that pinned builds retain
// (PrepareRetainedCorpora). It is the only domain artifact written here.
func (o Options) DomainCorpusDir() string { return filepath.Join(o.derivedRoot(), "domain-corpus") }

// Step is one unit of the plan: either a subprocess (Cmd non-empty) or an
// internal verification (Verify non-nil).
type Step struct {
	ID    string
	Title string
	Cmd   []string // argv; nil for internal steps
	Env   []string // extra environment (KEY=VALUE), appended to the parent env
	// Verify runs an in-process check for internal steps. It may emit
	// non-fatal findings through the provided callback and returns an error
	// only when the step must fail the plan.
	Verify        func(emit func(Event)) error
	VerifyContext func(context.Context, func(Event)) error
	// CheckCmd is the argv prefix an internal step runs as a subprocess, if
	// any; the step appends its scratch output path. It is recorded so the
	// plan can be checked against the commands the CLI registers.
	CheckCmd []string
}

// Plan is the ordered step list for one setup run.
type Plan struct {
	Steps []Step
	// Recheck before execution, not just asynchronous planning. A private
	// callback restricts fresh-capture permission to Reindex itself.
	checkTarget func() error
}

// BuildPlan assembles the canonical knowledge-setup sequence on the unified
// v2 engine (see buildPlanV2 for the steps). Every run is a cold build, so the
// same plan serves first-time setup and update runs.
func BuildPlan(o Options) (Plan, error) {
	return buildPlan(o, nil)
}

func buildPlan(o Options, captured *CapturedSource) (Plan, error) {
	if err := o.NormalizeSrc(); err != nil {
		return Plan{}, err
	}
	if err := o.CheckSupported(); err != nil {
		return Plan{}, err
	}
	if o.Src == "" {
		return Plan{}, fmt.Errorf("setup: Src is required")
	}
	if o.Out == "" {
		return Plan{}, fmt.Errorf("setup: Out is required")
	}
	checkTarget := func() error { return CheckMutableTarget(o.Out) }
	if captured != nil {
		checkTarget = func() error { return checkFreshCapturedCandidate(o, *captured) }
	}
	if err := checkTarget(); err != nil {
		return Plan{}, err
	}
	return buildPlanV2(o, checkTarget)
}

// buildPlanV2 assembles the unified CKS v2 single-DB setup sequence:
//
//  1. policy-fresh     (optional, DomainKnowledge + PolicyFile)   — cks domain sync
//  2. glossary-fresh   (optional, DomainKnowledge + GlossaryFile) — cks domain glossary-gen
//  3. build-scope      (optional, when FilelistConfig is set)     — cks filelist
//  4. vector-preflight (optional, when !SkipVector and embedder is ollama)
//  5. v2-build         — <cks-bin> build --mode=cks|ckg --src SRC --out OUT [...]
//  6. verify-v2        — checkpoint & verify OUT/graph_v2.db and write OUT/v2-manifest.json
func buildPlanV2(o Options, checkTarget func() error) (Plan, error) {
	cksBin := o.CksBin
	if cksBin == "" {
		cksBin = "cks"
	}

	steps := derivedFreshSteps(o, cksBin)
	if o.FilelistConfig != "" {
		steps = append(steps, Step{ID: "build-scope", Title: "Extract the build scope",
			Cmd: []string{cksBin, "filelist", "--src", o.Src, "--config", o.FilelistConfig, "--out", o.ScopePath()}})
	} else if o.BuildOptions.set() || len(o.BuildOptions.Binaries) > 0 {
		return Plan{}, fmt.Errorf("setup: build options need a build profile (filelist)")
	}

	mode := "cks"
	if o.SkipVector {
		mode = "ckg"
	}
	v2Cmd := []string{cksBin, "build", "--mode=" + mode, "--src", o.Src, "--out", o.Out}
	if o.FilelistConfig != "" {
		v2Cmd = append(v2Cmd, "--scope-file", o.ScopePath())
	}
	if len(o.BuildOptions.Tags) > 0 {
		v2Cmd = append(v2Cmd, "--build-tags="+strings.Join(o.BuildOptions.Tags, ","))
	}
	if !o.SkipVector {
		backend, err := NormalizeV2Embedder(o.Embedder)
		if err != nil {
			return Plan{}, err
		}
		model, ollamaURL := strings.TrimSpace(o.ModelName), strings.TrimSpace(o.OllamaURL)
		if backend == "ollama" {
			m := model
			if m == "" {
				m = DefaultV2OllamaModel
			}
			steps = append(steps, Step{ID: "vector-preflight", Title: "Preflight the Ollama embedder",
				Verify: func(emit func(Event)) error { return PreflightOllama(ollamaURL, m, emit) }})
		}
		v2Cmd = append(v2Cmd, "--embedder="+backend)
		if model != "" && backend == "ollama" {
			v2Cmd = append(v2Cmd, "--embed-model="+model)
		}
		if o.EmbedDim > 0 {
			v2Cmd = append(v2Cmd, fmt.Sprintf("--embed-dim=%d", o.EmbedDim))
		}
		if ollamaURL != "" && backend == "ollama" {
			v2Cmd = append(v2Cmd, "--ollama-url="+ollamaURL)
		}
		if o.MaxGitCommits > 0 {
			v2Cmd = append(v2Cmd, fmt.Sprintf("--max-git-commits=%d", o.MaxGitCommits))
		}
		extraDocs, err := planExtraDocRoots(o)
		if err != nil {
			return Plan{}, err
		}
		for _, root := range extraDocs {
			v2Cmd = append(v2Cmd, "--extra-docs", root)
		}
	}

	steps = append(steps, Step{ID: "v2-build", Title: "Build unified CKS v2 database (graph_v2.db)", Cmd: v2Cmd})

	opts := o
	steps = append(steps, Step{
		ID: "verify-v2", Title: "Verify unified CKS v2 database and write manifest",
		Verify: func(emit func(Event)) error {
			_, err := VerifyAndWriteV2Manifest(context.Background(), opts, emit)
			return err
		},
		VerifyContext: func(ctx context.Context, emit func(Event)) error {
			_, err := VerifyAndWriteV2Manifest(ctx, opts, emit)
			return err
		},
	})
	return Plan{Steps: steps, checkTarget: checkTarget}, nil
}

// derivedFreshSteps check the committed renderings of the domain entries
// (governance policy, alias glossary) against the entries before the build,
// so a pack whose entries moved on cannot ship a stale copy unnoticed.
func derivedFreshSteps(o Options, cksBin string) []Step {
	if o.DomainKnowledge == "" {
		return nil
	}
	var steps []Step
	add := func(id, title, label string, argv []string, committed string) {
		steps = append(steps, Step{
			ID: id, Title: title, CheckCmd: argv,
			Verify: func(emit func(Event)) error { return VerifyDerivedFresh(id, label, argv, committed, emit) },
			VerifyContext: func(ctx context.Context, emit func(Event)) error {
				return VerifyDerivedFreshContext(ctx, id, label, argv, committed, emit)
			},
		})
	}
	if o.PolicyFile != "" {
		add("policy-fresh", "Check the governance policy against the domain entries", "the governance policy",
			[]string{cksBin, "domain", "sync", "--project", o.DomainKnowledge, "--ckv-out", os.DevNull, "--ckg-out"}, o.PolicyFile)
	}
	if o.GlossaryFile != "" {
		add("glossary-fresh", "Check the alias glossary against the domain entries", "the alias glossary",
			[]string{cksBin, "domain", "glossary-gen", "--project", o.DomainKnowledge, "--out"}, o.GlossaryFile)
	}
	return steps
}

// planExtraDocRoots returns the ordered, deduplicated external document roots
// to forward to `cks build --extra-docs`. Exported DomainKnowledge corpora are
// included once retained/exported on disk (or RetainedCorporaPrepared is true).
func planExtraDocRoots(o Options) ([]string, error) {
	extra, err := ExtraDocumentRoots(o)
	if err != nil {
		return nil, err
	}
	var roots []string
	seen := make(map[string]bool)
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := filepath.Clean(trimmed)
		if abs, err := filepath.Abs(trimmed); err == nil {
			key = abs
		}
		if seen[key] {
			return
		}
		seen[key] = true
		roots = append(roots, trimmed)
	}
	if o.DomainKnowledge != "" {
		domainDir := o.DomainCorpusDir()
		if o.RetainedCorporaPrepared {
			addRoot(domainDir)
		} else if info, statErr := os.Stat(domainDir); statErr == nil && info.IsDir() {
			addRoot(domainDir)
		}
	}
	addRoot(o.SemanticCorpus)
	for _, r := range extra {
		addRoot(r)
	}
	if o.FlowCorpus != "" {
		addRoot(filepath.Dir(o.FlowCorpus))
	}
	return roots, nil
}
