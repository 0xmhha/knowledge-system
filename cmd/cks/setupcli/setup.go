// Package setupcli implements `cks setup`: it builds a complete knowledge
// dataset for a source tree in one command — the unified graph_v2.db (graph,
// vector knowledge and Git DAG) via `cks build`, then a verification step that
// stamps v2-manifest.json. It is the typed replacement for the per-project
// shell scripts that used to encode this sequence. v2 is the only engine; an
// explicit v1 selection fails at config time.
//
//	cks setup --src /path/to/repo --out /path/to/dataset \
//	    --embedder ollama --model-name qwen3-embedding:0.6b
//	# Recommended high-precision tier (MRL 512d):
//	cks setup --src /path/to/repo --out /path/to/dataset \
//	    --embedder ollama --model-name qwen3-embedding:4b --embed-dim 512
//
// The build is cold every time (it parses every file), so the same command
// serves both first-time setup and refresh runs.
//
// --progress selects the output contract: "text" (default) prints
// human-readable lines to stderr; "json" emits one JSON event object per
// line on stdout — the machine-readable stream orchestrators consume.
package setupcli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/0xmhha/knowledge-system/internal/setup"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"
)

// restartNote follows every current-symlink swap: a running MCP server holds
// open handles into the dataset it resolved at startup, so the swap is not
// visible to it until restart. Printing this here turns an operational
// tribal-knowledge trap into an explicit instruction at the moment it matters.
const restartNote = "note: running MCP servers still serve the previously opened dataset; restart them to pick up the new current"

// resolveAutoVersionContext names a blue-green version from pre-build identity:
// <src-HEAD commit8>, plus -<sha256(filelist config)8> when a filelist config
// is in play. Both halves are known before the build, so the version
// directory needs no post-build rename; the graph digest stays in the
// manifest as the verification value (a rebuild of the same version name is
// expected to reproduce it — a mismatch means the builder changed).
//
// Fail-closed rules: the source tree must be a git checkout with a clean
// tracked state (a dirty tree would make commit8 lie about what was
// indexed), and the resolved version directory must not already exist —
// intentional replacement means deleting it first or naming the version
// explicitly.
func resolveAutoVersionContext(ctx context.Context, out, src, filelistConfig, semanticCorpus string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if src == "" {
		return "", fmt.Errorf("--version auto: --src is required to resolve the source commit")
	}
	head, err := committedSourceCommitContext(ctx, src)
	if err != nil {
		return "", fmt.Errorf("--version auto: %w", err)
	}
	name := head[:8]
	if filelistConfig != "" {
		buf, err := os.ReadFile(filelistConfig)
		if err != nil {
			return "", fmt.Errorf("--version auto: read filelist config: %v", err)
		}
		sum := sha256.Sum256(buf)
		name += "-" + hex.EncodeToString(sum[:])[:8]
	}
	if semanticCorpus != "" {
		buf, err := os.ReadFile(filepath.Join(semanticCorpus, "manifest.json"))
		if err != nil {
			return "", fmt.Errorf("--version auto: read semantic corpus manifest: %w", err)
		}
		sum := sha256.Sum256(buf)
		name += "-s" + hex.EncodeToString(sum[:])[:8]
	}
	if out != "" {
		if _, err := os.Stat(filepath.Join(out, name)); err == nil {
			return "", fmt.Errorf("--version auto: version %s already exists under %s — delete it to rebuild, or pass an explicit --version name to keep both", name, out)
		}
	}
	return name, nil
}

// committedSourceCommitContext resolves the only source mode currently
// supported by the setup CLI. CKV can index untracked and Git-ignored eligible
// files, so both must be ruled out before stamping a Git commit onto citations.
func committedSourceCommitContext(ctx context.Context, src string) (string, error) {
	if src == "" {
		return "", fmt.Errorf("committed source requires --src")
	}
	head, err := gitOutputContext(ctx, src, "rev-parse", "HEAD")
	if err != nil || len(head) != 40 {
		return "", fmt.Errorf("resolve committed source HEAD at %s: %v", src, err)
	}
	status, err := gitOutputContext(ctx, src, "status", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("inspect committed source at %s: %w", src, err)
	}
	if status != "" {
		return "", fmt.Errorf("working tree at %s is dirty (tracked or untracked changes); commit or stash before a commit-identified build", src)
	}
	ignored, err := setup.CountIgnoredIndexableContext(ctx, src)
	if err != nil {
		return "", err
	}
	if ignored > 0 {
		return "", fmt.Errorf("%d Git-ignored source files may still be indexed by CKV; configure .ckvignore before a commit-identified build", ignored)
	}
	return head, nil
}

var setupGitRunner = execguard.NewRunner()

func gitOutputContext(ctx context.Context, dir string, args ...string) (string, error) {
	res, err := setupGitRunner.RunGit(ctx, dir, args, execguard.Options{})
	if err != nil {
		return "", fmt.Errorf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(res.Stdout)), nil
}

// NewCmd builds the `cks setup` command: the dataset build orchestrator
// (unified v2 build → verification), with blue-green versioning. The flag surface predates the command tree and stays on its
// own FlagSet; DisableFlagParsing hands the raw args through.
func NewCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "setup",
		Aliases:            []string{"index"},
		Short:              "Build a knowledge dataset (unified graph_v2.db + verification)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSetup(args)
		},
	}
}

// NewRollbackCmd exposes the existing checked pointer transition as a direct
// operator command. It shares the setup parser and its project/dataset guards.
func NewRollbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "rollback VERSION",
		Short:              "Switch current to a previously verified dataset version",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				return fmt.Errorf("rollback requires VERSION before setup flags")
			}
			return runSetup(append(args[1:], "--rollback", args[0]))
		},
	}
	// DisableFlagParsing forwards these arguments to the shared setup parser.
	// Declare them here as well so --help and documentation checks describe
	// the accepted operator surface accurately.
	cmd.Flags().String("config", "", "setup config containing the dataset root")
	cmd.Flags().String("out", "", "dataset root when no setup config is used")
	return cmd
}

// selfExecPath is the running cks binary — the domain and filelist steps
// self-exec it as subcommands, so the toolchain a build uses is exactly
// the binary that orchestrates it.
func selfExecPath() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return "cks"
}

// siblingBin prefers an engine binary sitting next to the running cks
// executable (the make-build layout drops ckg/ckv/cks into one bin/), and
// falls back to PATH resolution by name.
func siblingBin(name string) string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return name
}

type setupCLIOptions struct {
	opts          setup.Options
	sourceMode    string
	vectorBin     string
	progress      string
	version       string
	rollback      string
	gateTestBin   string
	gateTestArgs  []string
	holdForReview bool
}

type setupFlagBindings struct {
	cli       setupCLIOptions
	config    string
	buildTags string
}

func newSetupFlagSet() (*flag.FlagSet, *setupFlagBindings) {
	var b setupFlagBindings
	b.cli.sourceMode = "committed"
	b.cli.progress = "text"

	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.StringVar(&b.config, "config", "", "setup config file (e.g. projects/<name>/setup.yaml); explicit flags override its values")
	fs.StringVar(&b.cli.opts.Engine, "engine", "", "dataset engine: v2 (default; unified graph_v2.db). v1 was removed and is rejected")
	fs.StringVar(&b.cli.opts.ProjectID, "project-id", "", "stable project identity from cks init")
	fs.StringVar(&b.cli.sourceMode, "source-mode", "committed", "source capture: committed | working-tree | snapshot-only (latter two require --version and --project-id)")
	fs.StringVar(&b.cli.opts.Src, "src", "", "source tree to index (required)")
	fs.IntVar(&b.cli.opts.MaxCaptureFiles, "max-capture-files", 0, "maximum retained source files across all origins (default: 100000)")
	fs.Int64Var(&b.cli.opts.MaxCaptureFileBytes, "max-capture-file-bytes", 0, "maximum bytes per source file (default: 32 MiB)")
	fs.Int64Var(&b.cli.opts.MaxCaptureTotalBytes, "max-capture-total-bytes", 0, "maximum source bytes across all origins (default: 4 GiB)")
	fs.DurationVar(&b.cli.opts.BuildTimeout, "build-timeout", 0, "total build deadline, including capture and gates (default: 2h)")
	fs.Int64Var(&b.cli.opts.MinFreeBytes, "min-free-bytes", 0, "minimum output filesystem free-space reserve")
	fs.Int64Var(&b.cli.opts.MaxGitHistoryBytes, "max-git-history-bytes", 0, "maximum retained Git history bundle bytes for pinned builds (default: 1 GiB)")
	fs.StringVar(&b.cli.opts.Out, "out", "", "dataset root; the build writes <out>/graph_v2.db, or <out>/<version>/graph_v2.db with --version (required)")
	fs.StringVar(&b.cli.opts.GraphBin, "graph-bin", "", "ckg companion binary path hashed for backward-compatible dataset identity (engine-ckg digest role, preserving existing dataset IDs); not executed as a build step in v2 builds, which run only cks (default: ckg beside this binary, else PATH)")
	fs.StringVar(&b.cli.vectorBin, "vector-bin", "", "removed with the v1 engine")
	_ = fs.MarkDeprecated("vector-bin", "the v2 build runs only cks; the value is ignored")
	fs.StringVar(&b.cli.opts.PolicyFile, "policy-file", "", "governance policy YAML; pinned in the input digest and, with --domain-knowledge, checked against the entries")
	fs.StringVar(&b.cli.opts.SecurityPatternFile, "security-pattern-file", "", "security-pattern YAML; pinned in the input digest (not read by the v2 build)")
	fs.StringVar(&b.cli.opts.Embedder, "embedder", "", "embedding backend: ollama (default), hash, or mock (alias of hash)")
	fs.StringVar(&b.cli.opts.ModelName, "model-name", "", "vector embedding model name")
	fs.IntVar(&b.cli.opts.EmbedDim, "embed-dim", 0, "vector embedding dimension")
	fs.StringVar(&b.cli.opts.OllamaURL, "ollama-url", "", "ollama endpoint passed to cks build")
	fs.IntVar(&b.cli.opts.MaxGitCommits, "max-git-commits", 0, "maximum recent git commits to ingest into v2 knowledge DAG (0 = engine default 200)")
	fs.StringVar(&b.cli.opts.QueryPrefixPolicy, "query-prefix-policy", "", "removed with the v1 engine")
	_ = fs.MarkDeprecated("query-prefix-policy", "it was a v1 vector build option; the v2 build ignores it")
	fs.StringVar(&b.cli.opts.VectorBuildSources, "vector-build-sources", "", "JSON source-path list; pinned in the input digest (not read by the v2 build)")
	fs.StringVar(&b.cli.opts.VectorPolicy, "vector-policy", "", "vector chunk-categorization policy YAML; pinned in the input digest (not read by the v2 build)")
	fs.StringVar(&b.cli.opts.SemanticCorpus, "semantic-corpus", "", "reviewed semantic Markdown corpus directory; pinned builds retain it with the dataset")
	fs.StringArrayVar(&b.cli.opts.DocumentCorpora, "document-corpus", nil, "ordinary Markdown corpus directory to retain and index (repeatable; no semantic approval implied)")
	fs.StringVar(&b.cli.opts.FilelistConfig, "filelist", "", "build profile (filelist.yaml); cks filelist records <out>/build-scope.json with the dataset first")
	fs.StringVar(&b.cli.opts.BuildOptions.GOOS, "build-goos", "", "removed with the v1 scope extraction")
	fs.StringVar(&b.cli.opts.BuildOptions.GOARCH, "build-goarch", "", "removed with the v1 scope extraction")
	fs.StringVar(&b.cli.opts.BuildOptions.CGO, "build-cgo", "", "removed with the v1 scope extraction")
	fs.StringVar(&b.buildTags, "build-tags", "", "comma-separated Go build tags passed to cks build (requires --filelist)")
	fs.Func("build-binary", "removed with the v1 scope extraction", func(v string) error {
		b.cli.opts.BuildOptions.Binaries = append(b.cli.opts.BuildOptions.Binaries, v)
		return nil
	})
	// The build-target flags still parse so that CheckSupported can reject
	// them with the reason instead of an unknown-flag error.
	for _, name := range []string{"build-goos", "build-goarch", "build-cgo", "build-binary"} {
		_ = fs.MarkDeprecated(name, "the v2 build applies --build-tags only; setup rejects this flag")
	}
	fs.StringVar(&b.cli.opts.DomainKnowledge, "domain-knowledge", "", "project domain-knowledge dir; checks the committed policy and glossary against its entries, and pinned builds retain its rendered corpus")
	fs.StringVar(&b.cli.opts.DerivedDir, "derived-dir", "", "where the derived domain artifacts land (default: generated/ beside domain-knowledge)")
	fs.StringVar(&b.cli.opts.CodeRoot, "code-root", "", "working tree the project's authoritative_docs resolve against")
	fs.StringVar(&b.cli.opts.GlossaryFile, "glossary-file", "", "committed alias glossary; checked against the domain entries")
	fs.StringVar(&b.cli.opts.FlowCorpus, "flow-corpus", "", "curated flow-corpus JSONL; pinned builds retain its directory with the dataset")
	fs.StringVar(&b.cli.opts.CksBin, "cks-bin", "", "cks CLI that runs every planned step (default: this executable)")
	fs.BoolVar(&b.cli.opts.SkipVector, "skip-vector", false, "build only the structural graph (cks build --mode=ckg), no embedder")
	fs.StringVar(&b.cli.progress, "progress", "text", "progress output: text (stderr) or json (one event per line on stdout)")
	// Blue-green reindex (reindex-migration-design §4/§5). --out is the dataset
	// root holding version dirs + a `current` symlink.
	fs.StringVar(&b.cli.version, "version", "", "blue-green: build into <out>/<version>, gate it, then atomically promote <out>/current; \"auto\" (reserved) names the version <src-commit8>[-<filelist-config-sha8>]")
	fs.StringVar(&b.cli.rollback, "rollback", "", "blue-green: repoint <out>/current at an existing version and exit (no build)")
	fs.StringVar(&b.cli.gateTestBin, "gate-test-bin", "", "optional operator-specified test executable run directly in the repository root (no shell); candidate promotes only if it exits 0 on the pinned clean source")
	fs.StringArrayVar(&b.cli.gateTestArgs, "gate-test-arg", nil, "one argument for --gate-test-bin (repeatable, no shell expansion)")
	fs.BoolVar(&b.cli.holdForReview, "hold-for-review", false, "gate and retain the version without changing current; use for external patch review")
	return fs, &b
}

func parseSetupCLIOptions(args []string) (setupCLIOptions, error) {
	fs, b := newSetupFlagSet()
	if err := fs.Parse(args); err != nil {
		return setupCLIOptions{}, err
	}
	o := &b.cli.opts
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "build-tags" {
			o.BuildOptions.TagsSet = true
			for _, t := range strings.Split(b.buildTags, ",") {
				if t = strings.TrimSpace(t); t != "" {
					o.BuildOptions.Tags = append(o.BuildOptions.Tags, t)
				}
			}
		}
	})
	if c := o.BuildOptions.CGO; c != "" && c != "0" && c != "1" {
		return setupCLIOptions{}, fmt.Errorf("--build-cgo must be 0 or 1")
	}
	if b.cli.holdForReview && (b.cli.version == "" || b.cli.rollback != "") {
		return setupCLIOptions{}, fmt.Errorf("--hold-for-review requires a new --version build")
	}
	if b.config != "" {
		if err := mergeSetupConfig(fs, b.config, o, &b.cli.sourceMode); err != nil {
			return setupCLIOptions{}, err
		}
	}
	if err := o.NormalizeSrc(); err != nil {
		return setupCLIOptions{}, err
	}
	// Reject the removed v1 engine and v1-only build options before any
	// source capture or output directory is created.
	if err := o.CheckSupported(); err != nil {
		return setupCLIOptions{}, err
	}
	o.Engine = setup.EngineV2
	return b.cli, nil
}

func mergeSetupConfig(fs *flag.FlagSet, configPath string, o *setup.Options, sourceMode *string) error {
	base, err := setup.LoadConfig(configPath)
	if err != nil {
		return err
	}
	// Explicit flags win; unset flags take the config value.
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, entry := range []struct {
		name string
		dst  *string
		val  string
	}{
		{"src", &o.Src, base.Src},
		{"engine", &o.Engine, base.Engine},
		{"project-id", &o.ProjectID, base.ProjectID},
		{"out", &o.Out, base.Out},
		{"graph-bin", &o.GraphBin, base.GraphBin},
		{"policy-file", &o.PolicyFile, base.PolicyFile},
		{"security-pattern-file", &o.SecurityPatternFile, base.SecurityPatternFile},
		{"embedder", &o.Embedder, base.Embedder},
		{"model-name", &o.ModelName, base.ModelName},
		{"ollama-url", &o.OllamaURL, base.OllamaURL},
		{"query-prefix-policy", &o.QueryPrefixPolicy, base.QueryPrefixPolicy},
		{"vector-build-sources", &o.VectorBuildSources, base.VectorBuildSources},
		{"vector-policy", &o.VectorPolicy, base.VectorPolicy},
		{"semantic-corpus", &o.SemanticCorpus, base.SemanticCorpus},
		{"filelist", &o.FilelistConfig, base.FilelistConfig},
		{"domain-knowledge", &o.DomainKnowledge, base.DomainKnowledge},
		{"derived-dir", &o.DerivedDir, base.DerivedDir},
		{"code-root", &o.CodeRoot, base.CodeRoot},
		{"glossary-file", &o.GlossaryFile, base.GlossaryFile},
		{"flow-corpus", &o.FlowCorpus, base.FlowCorpus},
		{"cks-bin", &o.CksBin, base.CksBin},
	} {
		if !set[entry.name] {
			*entry.dst = entry.val
		}
	}
	if !set["source-mode"] && base.SourceMode != "" {
		*sourceMode = base.SourceMode
	}
	if !set["document-corpus"] {
		o.DocumentCorpora = append([]string{}, base.DocumentCorpora...)
	}
	if !set["max-capture-files"] {
		o.MaxCaptureFiles = base.MaxCaptureFiles
	}
	if !set["max-capture-file-bytes"] {
		o.MaxCaptureFileBytes = base.MaxCaptureFileBytes
	}
	if !set["max-capture-total-bytes"] {
		o.MaxCaptureTotalBytes = base.MaxCaptureTotalBytes
	}
	if !set["build-timeout"] {
		o.BuildTimeout = base.BuildTimeout
	}
	if !set["min-free-bytes"] {
		o.MinFreeBytes = base.MinFreeBytes
	}
	if !set["embed-dim"] {
		o.EmbedDim = base.EmbedDim
	}
	if !set["max-git-commits"] {
		o.MaxGitCommits = base.MaxGitCommits
	}
	if !set["skip-vector"] {
		o.SkipVector = base.SkipVector
	}
	return nil
}

func runSetup(args []string) (result error) {
	parsed, err := parseSetupCLIOptions(args)
	if err != nil {
		return err
	}
	o := parsed.opts
	sourceMode := &parsed.sourceMode
	vectorBin := &parsed.vectorBin
	progress := &parsed.progress
	version := &parsed.version
	rollback := &parsed.rollback
	gateTestBin := &parsed.gateTestBin
	gateTestArgs := &parsed.gateTestArgs
	holdForReview := &parsed.holdForReview
	if *vectorBin != "" {
		fmt.Fprintln(os.Stderr, "setup: --vector-bin ignored: the v2 build runs only cks")
	}
	if o.MaxGitCommits < 0 {
		return fmt.Errorf("--max-git-commits must be nonnegative")
	}
	// A versioned candidate is gated on graph/vector alignment and pins an
	// embedding identity, so it cannot be graph-only. Refuse before any source
	// capture creates the version directory.
	if *rollback == "" && *version != "" && o.SkipVector {
		return fmt.Errorf("skip_vector_unversioned: --skip-vector cannot be combined with --version")
	}
	if *holdForReview && (o.ProjectID == "" || o.SkipVector) {
		return fmt.Errorf("--hold-for-review requires a pinned project ID and a complete graph/vector candidate")
	}
	if o.MaxGitHistoryBytes < 0 {
		return fmt.Errorf("--max-git-history-bytes must be nonnegative")
	}

	emit, err := progressSink(*progress)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bounded, cancel, err := o.WithBuildDeadline(ctx)
	if err != nil {
		return err
	}
	ctx = bounded
	defer cancel()
	defer func() { result = setup.BuildContextError(ctx, result) }()
	if *rollback == "" && *version == "" && (o.MaxCaptureFiles != 0 || o.MaxCaptureFileBytes != 0 || o.MaxCaptureTotalBytes != 0 || o.MinFreeBytes != 0) {
		return fmt.Errorf("resource capture limits require a versioned setup")
	}
	if err := checkLegacyV1DatasetTarget(o.Out, *version, *rollback); err != nil {
		return err
	}

	// Self-exec + sibling defaults: every planned step runs this very binary;
	// the ckg companion (pinned in the input digest) resolves beside it first.
	if o.CksBin == "" {
		o.CksBin = selfExecPath()
	}
	if o.GraphBin == "" {
		o.GraphBin = siblingBin("ckg")
	}
	if *rollback == "" && o.Src != "" {
		manifestPath := filepath.Join(o.Src, ".cks", "knowledge", "manifest.yaml")
		if _, statErr := os.Lstat(manifestPath); statErr == nil {
			if *version == "" || o.ProjectID == "" {
				return fmt.Errorf("a local knowledge pack requires a pinned version and project ID")
			}
			lock, err := setup.VerifyKnowledgeLock(o.Src)
			if err != nil {
				return err
			}
			if lock.ProjectID != o.ProjectID {
				return fmt.Errorf("pack_incompatible: project ID differs from knowledge lock")
			}
			manifest, err := setup.ReadKnowledgeManifest(o.Src)
			if err != nil {
				return err
			}
			o.KnowledgeInputs = append(o.KnowledgeInputs, setup.KnowledgeInput{
				Role: "knowledge-overlay", Path: filepath.Join(o.Src, ".cks", "knowledge")})
			for _, selected := range manifest.SelectedPacks {
				o.ExternalOrigins = append(o.ExternalOrigins, setup.CaptureOrigin{
					ID: "knowledge:" + selected.PackID, Root: filepath.Join(o.Src, selected.Source)})
				o.KnowledgeInputs = append(o.KnowledgeInputs, setup.KnowledgeInput{
					Role: "knowledge-pack:" + selected.PackID, Path: filepath.Join(o.Src, selected.Source)})
			}
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
	}

	var preBuildCommit string
	var preBuildSnapshot setup.SourceIdentity
	var preBuildInputs string
	var preBuildDatasetID string
	if *rollback == "" {
		switch *sourceMode {
		case "committed":
			preBuildCommit, err = committedSourceCommitContext(ctx, o.Src)
		case "working-tree":
			if *version == "" || o.ProjectID == "" {
				return fmt.Errorf("working-tree mode requires --version and --project-id")
			}
			preBuildCommit, err = gitOutputContext(ctx, o.Src, "rev-parse", "HEAD")
			if len(preBuildCommit) != 40 {
				return fmt.Errorf("working-tree mode requires a Git HEAD")
			}
		case "snapshot-only":
			if *version == "" || o.ProjectID == "" {
				return fmt.Errorf("snapshot-only mode requires --version and --project-id")
			}
		default:
			return fmt.Errorf("unknown source mode %q", *sourceMode)
		}
		if err != nil {
			return err
		}
		if o.ProjectID != "" {
			if err := setup.PrepareRetainedCorpora(ctx, &o, setup.SubprocessRunner{}, emit); err != nil {
				return err
			}
			preBuildSnapshot, err = setup.SnapshotSourceIdentityWithLimits(ctx, o.Src, o.ProjectID, *sourceMode, preBuildCommit, o.CaptureLimits(), o.ExternalOrigins...)
			if err != nil {
				return err
			}
			preBuildInputs, err = setup.ConfiguredInputDigest(o)
			if err != nil {
				return err
			}
			if !o.SkipVector {
				embedding, err := setup.ResolveEmbeddingIdentity(ctx, o)
				if err != nil {
					return err
				}
				identity, err := setup.NewDatasetIdentity(preBuildSnapshot, embedding, preBuildInputs)
				if err != nil {
					return err
				}
				preBuildDatasetID = identity.DatasetID
				o.SnapshotID = preBuildSnapshot.SnapshotID
				o.DatasetID = preBuildDatasetID
				o.FileManifestDigest = preBuildSnapshot.FileManifestDigest
				o.CapturePolicyDigest = preBuildSnapshot.CapturePolicyDigest
				o.SourceMode = preBuildSnapshot.SourceMode
			}
		}
	}

	switch {
	case *rollback != "":
		// Repoint current at an existing version — no build.
		if err := setup.Rollback(o.Out, *rollback); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "setup: rolled back %s/current to %s\n", o.Out, *rollback)
		fmt.Fprintln(os.Stderr, restartNote)
	case *version != "":
		// Blue-green: build a new version, gate it, promote current on success.
		ver := *version
		if ver == "auto" {
			if *sourceMode == "committed" {
				ver, err = resolveAutoVersionContext(ctx, o.Out, o.Src, o.FilelistConfig, o.SemanticCorpus)
			} else {
				ver = "s" + preBuildSnapshot.SnapshotID[:12]
				if _, statErr := os.Lstat(filepath.Join(o.Out, ver)); statErr == nil {
					return fmt.Errorf("--version auto: %s already exists", ver)
				}
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "setup: --version auto resolved to %s\n", ver)
		}
		if *gateTestBin == "" && len(*gateTestArgs) > 0 {
			return fmt.Errorf("--gate-test-arg requires --gate-test-bin")
		}
		gateCommit := preBuildCommit
		if *sourceMode != "committed" {
			gateCommit = ""
		}
		gopt := setup.GateOptions{Src: o.Src,
			ExpectedSourceCommit: gateCommit, ExpectedSourceSnapshot: preBuildSnapshot,
			ExpectedInputDigest: preBuildInputs, ExpectedDatasetID: preBuildDatasetID,
			ExternalOrigins: o.ExternalOrigins, HoldForReview: *holdForReview}
		if *gateTestBin != "" {
			gopt.TestCommand = append([]string{*gateTestBin}, *gateTestArgs...)
		}
		if err := setup.Reindex(ctx, o, ver, gopt, setup.SubprocessRunner{}, emit); err != nil {
			return err
		}
		if *holdForReview {
			fmt.Fprintf(os.Stderr, "setup: validated %s/%s; held for review (current unchanged)\n", o.Out, ver)
		} else {
			fmt.Fprintf(os.Stderr, "setup: promoted %s/%s to current\n", o.Out, ver)
			fmt.Fprintln(os.Stderr, restartNote)
		}
	default:
		plan, err := setup.BuildPlan(o)
		if err != nil {
			return err
		}
		if err := setup.Execute(ctx, plan, setup.SubprocessRunner{}, emit); err != nil {
			return err
		}
		var graph struct {
			SrcCommit string `json:"src_commit"`
		}
		manifestPath := filepath.Join(o.Out, setup.V2ManifestFilename)
		manifestBytes, err := os.ReadFile(manifestPath)
		if err != nil {
			return fmt.Errorf("read built graph source coordinate: %w", err)
		}
		if err := json.Unmarshal(manifestBytes, &graph); err != nil || graph.SrcCommit != preBuildCommit {
			return fmt.Errorf("built graph source commit differs from the pre-build commit: %v", err)
		}
		postBuildCommit, err := committedSourceCommitContext(ctx, o.Src)
		if err != nil || postBuildCommit != preBuildCommit {
			return fmt.Errorf("source changed during build; dataset cannot be treated as a committed snapshot: %v", err)
		}
		if preBuildSnapshot.SnapshotID != "" {
			postBuildSnapshot, err := setup.CommittedSourceIdentity(o.Src, o.ProjectID, postBuildCommit)
			if err != nil || postBuildSnapshot != preBuildSnapshot {
				return fmt.Errorf("source snapshot changed during build: %v", err)
			}
			postBuildInputs, err := setup.ConfiguredInputDigest(o)
			if err != nil || postBuildInputs != preBuildInputs {
				return fmt.Errorf("build inputs changed during build: %v", err)
			}
			if !o.SkipVector {
				identity, err := setup.PublishCandidateIdentity(o.Out, postBuildSnapshot, postBuildInputs)
				if err != nil {
					return err
				}
				if identity.DatasetID != preBuildDatasetID {
					return fmt.Errorf("embedding identity changed during build")
				}
			}
		}
		fmt.Fprintln(os.Stderr, "setup: dataset ready at", o.Out)
	}
	return nil
}

func progressSink(mode string) (func(setup.Event), error) {
	switch mode {
	case "text":
		return func(e setup.Event) {
			switch e.Type {
			case "start":
				fmt.Fprintf(os.Stderr, "==> [%s] %s\n", e.Step, e.Message)
			case "output":
				fmt.Fprintf(os.Stderr, "    %s\n", e.Message)
			case "warning":
				fmt.Fprintf(os.Stderr, " !  [%s] %s\n", e.Step, e.Message)
			case "done":
				fmt.Fprintf(os.Stderr, "<== [%s] done\n", e.Step)
			case "error":
				fmt.Fprintf(os.Stderr, "ERR [%s] %s\n", e.Step, e.Message)
			}
		}, nil
	case "json":
		enc := json.NewEncoder(os.Stdout)
		return func(e setup.Event) { _ = enc.Encode(e) }, nil
	default:
		return nil, fmt.Errorf("unknown --progress %q (text|json)", mode)
	}
}

func isLegacyV1VersionDir(dir string) bool {
	if dir == "" || setup.IsV2VersionDir(dir) {
		return false
	}
	for _, rel := range []string{filepath.Join("graph", "manifest.json"), filepath.Join("vector", "manifest.json")} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			return true
		}
	}
	return false
}

func checkLegacyV1DatasetTarget(out, version, rollback string) error {
	if rollback != "" || out == "" {
		return nil
	}
	if isLegacyV1VersionDir(out) {
		return fmt.Errorf("requires_v2: legacy v1 dataset directory %s has no v2 %s or %s (v1 dataset digests are retired); rebuild with v2 `cks setup` into a fresh --out directory",
			out, setup.V2DBFilename, setup.V2ManifestFilename)
	}
	if version == "" {
		currentTarget, err := filepath.EvalSymlinks(filepath.Join(out, "current"))
		if err == nil && isLegacyV1VersionDir(currentTarget) {
			return fmt.Errorf("requires_v2: active dataset %s points to legacy v1 version %s without v2 %s or %s (v1 dataset digests are retired); rebuild with v2 `cks setup` into a fresh --out directory (or pass --version for a new v2 version)",
				out, filepath.Base(currentTarget), setup.V2DBFilename, setup.V2ManifestFilename)
		}
	}
	return nil
}
