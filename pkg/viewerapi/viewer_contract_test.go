package viewerapi

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

func readViewerSource(t *testing.T, name string) []byte {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "tools", "viewer", "src", "lib", name))
	if err != nil {
		t.Fatalf("read viewer source: %v", err)
	}
	return src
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
