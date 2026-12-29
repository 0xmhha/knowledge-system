package viewerapi

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

func readRepoFile(t *testing.T, path ...string) []byte {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, path...)...))
	if err != nil {
		t.Fatalf("read repository file: %v", err)
	}
	return src
}

func readViewerSource(t *testing.T, name string) []byte {
	t.Helper()
	return readRepoFile(t, "tools", "viewer", "src", "lib", name)
}

// TestViewerStylesEveryEdgeKind fails when a new edge kind has no group and
// style in the viewer. Such a kind would only show up under "Other".
func TestViewerStylesEveryEdgeKind(t *testing.T) {
	src := readViewerSource(t, "edges.ts")
	for _, id := range model.AllEdgeKindIDs() {
		row := regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(id.String()) + `:\s+(on|off)\('G[1-6]'`)
		if !row.Match(src) {
			t.Errorf("tools/viewer/src/lib/edges.ts has no row for edge kind %q", id)
		}
	}
}

// TestViewerBatchSizeMatchesServerLimit keeps the viewer's request size equal
// to the limit this server enforces.
func TestViewerBatchSizeMatchesServerLimit(t *testing.T) {
	want := fmt.Sprintf("const MAX_IDS_PER_REQUEST = %d;", maxPostIDs)
	if !regexp.MustCompile(regexp.QuoteMeta(want)).Match(readViewerSource(t, "api.ts")) {
		t.Errorf("tools/viewer/src/lib/api.ts does not contain %q", want)
	}
}

// TestViewerOffersEveryDecisionStatus keeps the status filter of the viewer
// equal to the statuses that the database accepts for a decision.
func TestViewerOffersEveryDecisionStatus(t *testing.T) {
	quoted := regexp.MustCompile(`'(\w+)'`)
	statuses := func(name string, src []byte, list string) []string {
		t.Helper()
		m := regexp.MustCompile(list).FindSubmatch(src)
		if m == nil {
			t.Fatalf("no decision statuses in %s", name)
		}
		var out []string
		for _, q := range quoted.FindAllSubmatch(m[1], -1) {
			out = append(out, string(q[1]))
		}
		return out
	}
	stored := statuses("schema_v2.sql", readRepoFile(t, "pkg", "store", "sqlite", "schema_v2.sql"),
		`(?s)CREATE TABLE IF NOT EXISTS pending_decisions .*?CHECK \(status IN \(([^)]*)\)`)
	offered := statuses("api.ts", readViewerSource(t, "api.ts"), `(?s)DECISION_STATUSES = \[([^\]]*)\]`)
	if !slices.Equal(offered, stored) {
		t.Errorf("tools/viewer/src/lib/api.ts offers %q, the database accepts %q", offered, stored)
	}
}
