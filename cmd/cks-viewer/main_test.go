package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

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

func TestCKSViewer_HTTPServerTimeoutsAndAuthTokenFile(t *testing.T) {
	srv := newViewerHTTPServer(http.NewServeMux())
	if srv.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 5s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 30*time.Second {
		t.Fatalf("ReadTimeout = %v, want 30s", srv.ReadTimeout)
	}
	if srv.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %v, want 120s", srv.IdleTimeout)
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "knowledge.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	tokFile := filepath.Join(dir, "viewer.token")
	opts := parseFlags([]string{"--db", dbPath, "--auth-token-file", tokFile}, io.Discard)
	if opts.authTokenFile != tokFile {
		t.Fatalf("parsed authTokenFile = %q, want %q", opts.authTokenFile, tokFile)
	}

	h, cleanup, _, err := buildHandler(opts)
	if err != nil {
		t.Fatalf("buildHandler with auth-token-file: %v", err)
	}
	defer cleanup()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(tokFile)
		if err != nil {
			t.Fatalf("stat token file: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token file perm = %04o, want 0600", info.Mode().Perm())
		}
	}
	tokBytes, err := os.ReadFile(tokFile)
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(string(tokBytes))

	ts := httptest.NewServer(h)
	defer ts.Close()

	reqNoAuth, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqNoAuth.Host = "127.0.0.1:8080"
	respNoAuth, err := http.DefaultClient.Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", respNoAuth.StatusCode)
	}

	reqBadAuth, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqBadAuth.Host = "127.0.0.1:8080"
	reqBadAuth.Header.Set("Authorization", "Bearer wrong")
	respBadAuth, err := http.DefaultClient.Do(reqBadAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBadAuth.Body.Close()
	if respBadAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong auth status = %d, want 401", respBadAuth.StatusCode)
	}

	reqOK, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/api/v2/manifest", nil)
	reqOK.Host = "127.0.0.1:8080"
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("valid auth status = %d, want 200", respOK.StatusCode)
	}
}

func TestCKSViewer_LoginNotice(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "viewer.token")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // print the startup lines, then shut down at once

	for _, tc := range []struct {
		name, tokenFile string
		wantNotice      bool
	}{{"token on", tokFile, true}, {"token off", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			err := run(ctx, viewerOptions{apiURL: "http://127.0.0.1:9", authTokenFile: tc.tokenFile}, &stderr)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			out := stderr.String()
			if got := strings.Contains(out, "password"); got != tc.wantNotice {
				t.Fatalf("login notice present = %t, want %t: %s", got, tc.wantNotice, strings.ReplaceAll(out, dir, "<dir>"))
			}
			if !tc.wantNotice {
				return
			}
			raw, err := os.ReadFile(tokFile)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, strings.TrimSpace(string(raw))) {
				t.Fatal("startup output contains the token")
			}
			if !strings.Contains(out, tokFile) {
				t.Fatal("startup output does not name the token file")
			}
		})
	}
}
