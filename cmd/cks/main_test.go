package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestPublicCLIErrorUsesStableCodeWithoutLeakingNestedDetails(t *testing.T) {
	for _, tc := range []struct{ input, code string }{
		{"resource_limit: /tmp/secret.yaml contains API_KEY=value", "resource_limit"},
		{"build_timeout: /tmp/secret.yaml contains API_KEY=value", "build_timeout"},
		{"durability_uncertain: /tmp/stage/secret.yaml contains API_KEY=value", "durability_uncertain"},
		{"versioned_setup_required: /tmp/stage/secret.yaml contains API_KEY=value", "versioned_setup_required"},
		{"pack_lock_mismatch: /tmp/stage/secret.yaml contains API_KEY=value", "pack_lock_mismatch"},
		{"promote candidate: snapshot_mismatch: /private/tmp/staging", "snapshot_mismatch"},
		{"config_invalid: load sanitize ruleset: open /tmp/secret.yaml: no such file", "config_invalid"},
		{"output_exists: config: \"/tmp/stage/secret.yaml\" already exists", "output_exists"},
		{"skip_vector_unversioned: --skip-vector cannot be combined with --version", "skip_vector_unversioned"},
		{"/tmp/stage/secret.yaml: engine_removed: setup engine v1 was removed", "engine_removed"},
		{"open /tmp/stage/secret.yaml: permission denied", "operation_failed"},
	} {
		body, err := json.Marshal(publicCLIError(fmt.Errorf("%s", tc.input)))
		if err != nil {
			t.Fatal(err)
		}
		var got cliError
		if err := json.Unmarshal(body, &got); err != nil || got.Code != tc.code || got.Message == "" ||
			strings.Contains(string(body), "secret.yaml") || strings.Contains(string(body), "API_KEY") ||
			strings.Contains(string(body), "/tmp/") || strings.Contains(string(body), "staging") {
			t.Fatalf("unsafe CLI error: %s, %v", body, err)
		}
	}
}

func TestRootHelpListsBuildAndPersistentModeDefaultCKS(t *testing.T) {
	root := newRootCmd()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("cks --help failed: %v", err)
	}

	helpOut := stdout.String()
	for _, want := range []string{"build", "reindex", "setup", "mcp", "ontology", "ext", "--mode", `(default "cks")`} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("expected %q in cks --help output:\n%s", want, helpOut)
		}
	}

	modeFlag := root.PersistentFlags().Lookup("mode")
	if modeFlag == nil || modeFlag.DefValue != "cks" {
		t.Fatalf("expected persistent --mode default \"cks\", got %+v", modeFlag)
	}
}
