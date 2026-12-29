package viewerapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/memory"
)

// newKindFixture serves one symbol per kind of interest. The constant carries
// the LangKind the TypeScript frontend gives it, which is another kind's name.
func newKindFixture(t *testing.T) *Server {
	t.Helper()
	st := memory.New()
	vg, err := st.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	var syms []model.Symbol
	for i, s := range []struct{ name, kind, langKind string }{
		{"Run", "callable", "Go Function"},
		{"app", "module", "Module"},
		{"react", "module", "ExternalPackage"},
		{"LIMIT", "constant", "Variable"},
		{"count", "variable", "Variable"},
	} {
		syms = append(syms, model.Symbol{
			SymPK: int64(i + 1), ViewGen: vg, SymbolID: s.name, Kind: s.kind, LangKind: s.langKind,
			Name: s.name, SimpleName: s.name, QualifiedName: s.name, Layer: model.LayerProduction,
		})
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}
	srv, err := New(Config{Graph: st})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func TestGraphNodes_KindFilters(t *testing.T) {
	srv := newKindFixture(t)
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"no filter", "", []string{"LIMIT", "Run", "app", "count", "react"}},
		{"one kind", "kind=module", []string{"app", "react"}},
		{"several kinds", "kind=module,callable", []string{"Run", "app", "react"}},
		{"case and spaces are ignored", "kind=%20Module%20,", []string{"app", "react"}},
		{"unknown kind matches nothing", "kind=widget", []string{}},
		{"kind does not match a LangKind", "kind=variable", []string{"count"}},
		{"exclude does not match a LangKind", "exclude=variable", []string{"LIMIT", "Run", "app", "react"}},
		{"exclude wins over kind", "kind=module,callable&exclude=module", []string{"Run"}},
		{"kind applies before the limit", "kind=variable&limit=1", []string{"count"}},
		{"kind with ranking", "top=pagerank&kind=module", []string{"app", "react"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/nodes?"+tt.query, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Nodes []graphNodeDTO `json:"nodes"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			got := make([]string, 0, len(resp.Nodes))
			for _, n := range resp.Nodes {
				got = append(got, n.Name)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("nodes = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGraphNodes_KindFilterReportsStoreError(t *testing.T) {
	srv, err := New(Config{Graph: failingGraphReader{err: errors.New("store is gone")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	rec := doViewerReq(t, srv, http.MethodGet, "/api/v2/graph/nodes?kind=module", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}
