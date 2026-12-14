package viewercli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func TestViewerCLI_DirectSQLiteModeAndExport(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "knowledge.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatal(err)
	}
	vg, err := st.BeginViewGen(0, "deadbeef", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertSymbols([]model.Symbol{{
		SymPK: 1, ViewGen: vg, SymbolID: "go:m:f.go#Main", Language: "go", Kind: "callable",
		Name: "Main", SimpleName: "Main", QualifiedName: "m.Main", Layer: model.LayerProduction,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	for _, cfg := range []viewerConfig{
		{dbPath: dbPath},
		{graphPath: dir},
	} {
		h, cleanup, _, err := buildViewerHandler(cfg)
		if err != nil {
			t.Fatalf("buildViewerHandler(%+v): %v", cfg, err)
		}
		ts := httptest.NewServer(h)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/api/v2/manifest", nil)
		req.Host = "127.0.0.1:8080"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ts.Close()
			cleanup()
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ts.Close()
		cleanup()

		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"nodes":1`) {
			t.Fatalf("manifest = %d %s", resp.StatusCode, string(body))
		}
	}

	// Test `cks viewer export --out ...`
	exportDir := filepath.Join(t.TempDir(), "out")
	cmd := NewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"export", "--out", exportDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("viewer export: %v", err)
	}
	if _, err := os.Stat(filepath.Join(exportDir, "index.html")); err != nil {
		t.Fatalf("expected index.html in exported directory: %v", err)
	}
}

func TestViewerCLI_FlagValidation(t *testing.T) {
	cmd := NewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected error when neither --db/--graph nor --api-url is set")
	}

	cmd2 := NewCmd()
	cmd2.SetOut(io.Discard)
	cmd2.SetErr(io.Discard)
	cmd2.SetArgs([]string{"--db", "/a.db", "--graph", "/b.db"})
	if err := cmd2.Execute(); err == nil {
		t.Fatal("expected error when conflicting --db and --graph are both set")
	}

	for _, name := range []string{"db", "graph", "api-url", "port", "open", "static-dir", "allow-remote-api", "auth-token-file"} {
		if NewCmd().Flags().Lookup(name) == nil {
			t.Fatalf("expected flag --%s on viewer command", name)
		}
	}
}
