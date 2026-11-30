package execflow

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/graph/buildpipe"
	"github.com/0xmhha/knowledge-system/internal/graph/persist"
)

// TestReflectHeldReceive: on a default build, the receive on a channel
// handed to a feed that delivers by reflection names the field that holds
// it and says its deliveries are not followed, instead of "no send in the
// build" or a sender of another feed.
func TestReflectHeldReceive(t *testing.T) {
	out := t.TempDir()
	if _, err := buildpipe.Run(buildpipe.Options{SrcRoot: "../../../internal/graph/parse/golang/testdata/concurrency", OutDir: out,
		Languages: []string{"go"}, CKGVersion: "test", NoCache: true}); err != nil {
		t.Fatal(err)
	}
	s, err := persist.OpenReadOnly(filepath.Join(out, "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	text, err := Trace(s, Query{Seed: "mutex_fixture.XferHandle", Depth: OwnStepsOnly})
	if err != nil {
		t.Fatal(err)
	}
	// The receive step and the notes under it, up to the next step.
	var recv string
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if !strings.Contains(l, "reflect_chans.go:73") {
			continue
		}
		recv = l
		for _, n := range lines[i+1:] {
			if !strings.HasPrefix(strings.TrimSpace(n), "- ") {
				break
			}
			recv += "\n" + n
		}
		break
	}
	if !strings.Contains(recv, "xferFeed.inbox") || !strings.Contains(recv, "through reflection") ||
		strings.Contains(recv, "woken by") || strings.Contains(recv, "nothing in the build sends") {
		t.Errorf("receive step %q, want the reflection holder; trace:\n%s", recv, text)
	}
}
