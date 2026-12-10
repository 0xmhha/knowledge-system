package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

func TestCKSViewer_RejectsSSRFApiURL(t *testing.T) {
	_, _, _, err := buildHandler(viewerOptions{
		apiURL: "http://169.254.169.254/latest/meta-data/",
	})
	if !errors.Is(err, httpguard.ErrNonLoopbackURL) {
		t.Fatalf("expected ErrNonLoopbackURL, got %v", err)
	}

	_, _, _, err = buildHandler(viewerOptions{
		apiURL: "file:///etc/passwd",
	})
	if err == nil {
		t.Fatal("expected error for file:// scheme")
	}
}

func TestCKSViewer_ServesReadOnlySQLiteInProcess(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "knowledge.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatal(err)
	}
	vg, err := st.BeginViewGen(0, "abc", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertSymbols([]model.Symbol{{
		SymPK: 1, ViewGen: vg, SymbolID: "go:m:a.go#Foo", Language: "go", Kind: "callable",
		Name: "Foo", SimpleName: "Foo", QualifiedName: "m.Foo", Layer: model.LayerProduction,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// Test both --db file and --graph directory convenience alias.
	for _, opts := range []viewerOptions{
		{dbPath: dbPath},
		{graphPath: dir},
	} {
		h, cleanup, _, err := buildHandler(opts)
		if err != nil {
			t.Fatalf("buildHandler(%+v): %v", opts, err)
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
}
