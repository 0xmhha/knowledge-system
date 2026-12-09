package main

import (
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/cks"
)

func TestCKVRootCmd(t *testing.T) {
	t.Parallel()
	root := newRootCmd()
	if root.Use != "ckv" {
		t.Fatalf("Use = %q, want ckv", root.Use)
	}
	modeFlag := root.PersistentFlags().Lookup("mode")
	if modeFlag == nil || modeFlag.DefValue != cks.ModeVectorOnly.String() {
		t.Fatalf("default --mode = %v, want %q", modeFlag, cks.ModeVectorOnly)
	}
	for _, sub := range []string{"build", "reindex", "mcp"} {
		if cmd, _, err := root.Find([]string{sub}); err != nil || cmd == nil || cmd.Name() != sub {
			t.Fatalf("missing subcommand %q (cmd=%v, err=%v)", sub, cmd, err)
		}
	}
}
