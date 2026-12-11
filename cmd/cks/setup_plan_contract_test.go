package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/internal/setup"
)

// contractCksBin is the binary name the contract plans use. Every planned
// command must run cks; no other engine binary exists any more.
const contractCksBin = "cks"

// contractScratchPath stands in for the scratch output path an in-process
// check appends to its renderer argv (Step.CheckCmd).
const contractScratchPath = "/scratch/rendered"

// TestSetupPlanArgvMatchesRegisteredCLI is the contract between the setup
// planner and the CLI it drives. It builds the real cks command tree in
// process and checks that every argv `cks setup` can plan names registered
// subcommands, registered flags and acceptable positional arguments. The
// setup tests run plans with fake runners, so without this check a plan that
// calls a removed command (as the v1 plan did with `ckg scope`, `ckv build`
// and `ckg validate`) passes every unit test and fails only in production.
func TestSetupPlanArgvMatchesRegisteredCLI(t *testing.T) {
	pack := t.TempDir()
	base := setup.Options{Src: "/repo", Out: "/dataset", CksBin: contractCksBin}
	with := func(edit func(*setup.Options)) setup.Options {
		o := base
		edit(&o)
		return o
	}
	cases := map[string]setup.Options{
		"default engine":  with(func(o *setup.Options) {}),
		"explicit v2":     with(func(o *setup.Options) { o.Engine = "v2"; o.Embedder = "hash" }),
		"mock alias":      with(func(o *setup.Options) { o.Embedder = "mock"; o.EmbedDim = 128 }),
		"skip vector":     with(func(o *setup.Options) { o.SkipVector = true }),
		"max git commits": with(func(o *setup.Options) { o.Embedder = "hash"; o.MaxGitCommits = 25 }),
		"ollama tier": with(func(o *setup.Options) {
			o.Embedder = "ollama"
			o.ModelName = "qwen3-embedding:4b"
			o.EmbedDim = 512
			o.OllamaURL = "http://127.0.0.1:11434"
			o.MaxGitCommits = 100
		}),
		"filelist and tags": with(func(o *setup.Options) {
			o.Embedder = "hash"
			o.FilelistConfig = "/pack/filelist.yaml"
			o.BuildOptions = setup.BuildOptions{Tags: []string{"ckzg", "x"}, TagsSet: true}
		}),
		"domain artifacts": with(func(o *setup.Options) {
			o.Embedder = "hash"
			o.DomainKnowledge = filepath.Join(pack, "domain-knowledge")
			o.PolicyFile = filepath.Join(pack, "policies", "graph.yaml")
			o.GlossaryFile = filepath.Join(pack, "domain-knowledge", "glossary.yaml")
			o.FlowCorpus = filepath.Join(pack, "flow", "corpus.jsonl")
		}),
	}
	checked := 0
	for name, o := range cases {
		plan, err := setup.BuildPlan(o)
		if err != nil {
			t.Fatalf("%s: BuildPlan: %v", name, err)
		}
		for _, step := range plan.Steps {
			if len(step.Cmd) > 0 {
				if err := checkArgvAgainstCLI(step.Cmd); err != nil {
					t.Errorf("%s: step %s argv %q: %v", name, step.ID, step.Cmd, err)
				}
				checked++
			}
			if len(step.CheckCmd) > 0 {
				argv := append(append([]string{}, step.CheckCmd...), contractScratchPath)
				if err := checkArgvAgainstCLI(argv); err != nil {
					t.Errorf("%s: step %s renderer argv %q: %v", name, step.ID, argv, err)
				}
				checked++
			}
		}
	}

	// Pinned builds render the domain corpus before capture; that subprocess
	// is planned outside BuildPlan.
	for _, codeRoot := range []string{"", "/checkout"} {
		o := with(func(o *setup.Options) {
			o.Embedder = "hash"
			o.DomainKnowledge = filepath.Join(pack, "domain-knowledge")
			o.CodeRoot = codeRoot
		})
		rec := &argvRecorder{}
		if err := setup.PrepareRetainedCorpora(context.Background(), &o, rec, nil); err != nil {
			t.Fatalf("PrepareRetainedCorpora(code root %q): %v", codeRoot, err)
		}
		if len(rec.argvs) != 1 {
			t.Fatalf("PrepareRetainedCorpora(code root %q) ran %d commands, want 1", codeRoot, len(rec.argvs))
		}
		if err := checkArgvAgainstCLI(rec.argvs[0]); err != nil {
			t.Errorf("domain export argv %q: %v", rec.argvs[0], err)
		}
		checked++
	}
	// Guard against a vacuous pass: each case plans at least the build.
	if checked < len(cases)+2 {
		t.Fatalf("checked %d argvs, want at least %d", checked, len(cases)+2)
	}
}

// TestSetupPlanContractRejectsRemovedCommands proves the checker would have
// failed the removed v1 plan.
func TestSetupPlanContractRejectsRemovedCommands(t *testing.T) {
	for _, argv := range [][]string{
		{"ckg", "build", "--src", "/repo", "--out", "/dataset/graph"},
		{"cks", "scope", "--src", "/repo", "--profile", "/pack/filelist.yaml"},
		{"cks", "validate", "--graph", "/dataset/graph"},
		{"cks", "build", "--src", "/repo", "--out", "/dataset/vector", "--ckg", "/dataset/graph"},
		{"cks", "filelist", "--src", "/repo", "--profile", "/pack/filelist.yaml"},
		{"cks", "domain", "bogus", "--project", "/pack"},
		{"cks", "build", "stray-positional"},
		{"cks"},
	} {
		if err := checkArgvAgainstCLI(argv); err == nil {
			t.Errorf("contract accepted %q", argv)
		}
	}
}

// checkArgvAgainstCLI resolves argv against a fresh cks command tree: the
// binary must be cks, each leading word must name a registered subcommand,
// the resolved command must be runnable, every flag must be registered on it
// (or inherited), and the positional arguments must satisfy its Args rule.
func checkArgvAgainstCLI(argv []string) error {
	if len(argv) == 0 || filepath.Base(argv[0]) != contractCksBin {
		return fmt.Errorf("binary %q is not %s", argv[0], contractCksBin)
	}
	cmd := newRootCmd()
	args := argv[1:]
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") && cmd.HasSubCommands() {
		next := findSubcommand(cmd, args[0])
		if next == nil {
			return fmt.Errorf("%q has no subcommand %q", cmd.CommandPath(), args[0])
		}
		cmd, args = next, args[1:]
	}
	if !cmd.Runnable() {
		return fmt.Errorf("%q is not a runnable command", cmd.CommandPath())
	}
	if cmd.DisableFlagParsing {
		return fmt.Errorf("%q parses its own flags; the contract cannot check them", cmd.CommandPath())
	}
	if err := cmd.ParseFlags(args); err != nil {
		return fmt.Errorf("%q: %w", cmd.CommandPath(), err)
	}
	if err := cmd.ValidateArgs(cmd.Flags().Args()); err != nil {
		return fmt.Errorf("%q: %w", cmd.CommandPath(), err)
	}
	if err := cmd.ValidateRequiredFlags(); err != nil {
		return fmt.Errorf("%q: %w", cmd.CommandPath(), err)
	}
	if err := cmd.ValidateFlagGroups(); err != nil {
		return fmt.Errorf("%q: %w", cmd.CommandPath(), err)
	}
	return nil
}

func findSubcommand(parent *cobra.Command, name string) *cobra.Command {
	for _, child := range parent.Commands() {
		if child.Name() == name || child.HasAlias(name) {
			return child
		}
	}
	return nil
}

// argvRecorder is a setup.Runner that records subprocess argv instead of
// running it, and runs in-process checks as usual.
type argvRecorder struct{ argvs [][]string }

func (r *argvRecorder) Run(_ context.Context, s setup.Step, emit func(setup.Event)) error {
	if len(s.Cmd) > 0 {
		r.argvs = append(r.argvs, append([]string{}, s.Cmd...))
		return nil
	}
	if s.Verify != nil {
		return s.Verify(emit)
	}
	return nil
}
