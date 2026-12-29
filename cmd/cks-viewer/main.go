// Command cks-viewer serves the standalone Pure-Go knowledge dashboard directly
// over a read-only SQLite v2 database (or proxies an existing loopback API).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/vector"
	"github.com/0xmhha/knowledge-system/pkg/viewerapi"
)

type viewerOptions struct {
	dbPath         string
	graphPath      string
	apiURL         string
	port           int
	open           bool
	staticDir      string
	allowRemoteAPI bool
	authTokenFile  string
}

func main() {
	opts := parseFlags(os.Args[1:], os.Stderr)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, opts, os.Stderr); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "cks-viewer: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags(args []string, stderr io.Writer) viewerOptions {
	fs := flag.NewFlagSet("cks-viewer", flag.ExitOnError)
	fs.SetOutput(stderr)

	var opts viewerOptions
	fs.StringVar(&opts.dbPath, "db", "", "path to v2 SQLite knowledge database")
	fs.StringVar(&opts.graphPath, "graph", "", "convenience alias for database file or directory containing knowledge.db")
	fs.StringVar(&opts.apiURL, "api-url", "", "existing viewer/API base URL (e.g. http://127.0.0.1:8081)")
	fs.IntVar(&opts.port, "port", 8080, "dashboard HTTP port")
	fs.BoolVar(&opts.open, "open", false, "open browser on start")
	fs.StringVar(&opts.staticDir, "static-dir", os.Getenv("CKS_DEV_VIEWER_DIR"), "override embedded static assets directory")
	fs.BoolVar(&opts.allowRemoteAPI, "allow-remote-api", false, "allow --api-url to target non-loopback hosts (unsafe on untrusted networks)")
	fs.StringVar(&opts.authTokenFile, "auth-token-file", "", "optional path to a 0600 token file (created if missing) protecting HTTP endpoints: browser login password or bearer token")
	_ = fs.Parse(args)
	return opts
}

func run(ctx context.Context, opts viewerOptions, stderr io.Writer) error {
	handler, cleanup, modeDesc, err := buildHandler(opts)
	if err != nil {
		return err
	}
	defer cleanup()

	addr := fmt.Sprintf("127.0.0.1:%d", opts.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	actualAddr := ln.Addr().String()
	_, _ = fmt.Fprintf(stderr, "cks-viewer: dashboard on http://%s (%s)\n", actualAddr, modeDesc)
	if tokenFile := strings.TrimSpace(opts.authTokenFile); tokenFile != "" {
		_, _ = fmt.Fprintf(stderr, "cks-viewer: %s\n", viewerapi.LoginNotice(tokenFile))
	}

	if opts.open {
		go openBrowser("http://" + actualAddr)
	}

	srv := newViewerHTTPServer(handler)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	err = srv.Serve(ln)
	<-stopped
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newViewerHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func buildHandler(opts viewerOptions) (http.Handler, func(), string, error) {
	dbArg := strings.TrimSpace(opts.dbPath)
	graphArg := strings.TrimSpace(opts.graphPath)
	apiArg := strings.TrimSpace(opts.apiURL)

	if dbArg != "" && graphArg != "" && filepath.Clean(dbArg) != filepath.Clean(graphArg) {
		return nil, func() {}, "", errors.New("--db and --graph conflict; specify only one")
	}
	if dbArg == "" {
		dbArg = graphArg
	}
	if (dbArg == "") == (apiArg == "") {
		return nil, func() {}, "", errors.New("exactly one of --db/--graph or --api-url is required")
	}

	var authToken string
	if tokPath := strings.TrimSpace(opts.authTokenFile); tokPath != "" {
		tok, err := httpguard.LoadOrCreateTokenFile(tokPath)
		if err != nil {
			return nil, func() {}, "", fmt.Errorf("--auth-token-file: %w", err)
		}
		authToken = tok
	}

	if apiArg != "" {
		baseURL, err := httpguard.ValidateLoopbackURL(apiArg, opts.allowRemoteAPI)
		if err != nil {
			if errors.Is(err, httpguard.ErrNonLoopbackURL) {
				return nil, func() {}, "", fmt.Errorf("--api-url: %w (pass --allow-remote-api to allow non-loopback targets)", err)
			}
			return nil, func() {}, "", fmt.Errorf("--api-url: %w", err)
		}
		h, err := viewerapi.NewProxyHandlerWithAuth(baseURL, opts.staticDir, authToken)
		if err != nil {
			return nil, func() {}, "", err
		}
		return h, func() {}, "proxy " + baseURL.Redacted(), nil
	}

	resolvedDB, err := resolveSQLiteDBPath(dbArg)
	if err != nil {
		return nil, func() {}, "", err
	}
	st, err := sqlite.OpenReadOnly(resolvedDB)
	if err != nil {
		return nil, func() {}, "", fmt.Errorf("open read-only database: %w", err)
	}

	var queryEmbedder spi.QueryEmbedder
	if embedModel, dims, _, err := st.DetectVectorEmbedConfig(); err == nil {
		if strings.HasPrefix(embedModel, "local-hash-") && dims > 0 {
			queryEmbedder = vector.NewLocalHashEmbedder(dims)
		}
	}

	srv, err := viewerapi.New(viewerapi.Config{
		Graph:         st.Graph(),
		Vector:        st.Vector(),
		Ontology:      st.Ontology(),
		Governance:    st.Governance(),
		QueryEmbedder: queryEmbedder,
		StaticDir:     opts.staticDir,
		DBLabel:       filepath.Base(resolvedDB),
		AuthToken:     authToken,
	})
	if err != nil {
		_ = st.Close()
		return nil, func() {}, "", err
	}

	cleanup := func() {
		_ = srv.Close()
		_ = st.Close()
	}
	return srv, cleanup, "db " + filepath.Base(resolvedDB), nil
}

func resolveSQLiteDBPath(raw string) (string, error) {
	info, err := os.Stat(raw)
	if err != nil {
		return "", fmt.Errorf("stat database path: %w", err)
	}
	if !info.IsDir() {
		return raw, nil
	}
	for _, name := range []string{"knowledge.db", "graph_v2.db", "graph.db"} {
		candidate := filepath.Join(raw, name)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no SQLite database found in directory %q", filepath.Base(raw))
}

func openBrowser(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	_ = cmd.Run()
}
