// Package viewercli implements the `cks viewer` command group, serving the
// unified Pure-Go knowledge dashboard directly over a read-only SQLite v2
// database (--db / --graph) or reverse-proxying an existing loopback API (--api-url).
package viewercli

import (
	"context"
	"errors"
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

	"github.com/spf13/cobra"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/vector"
	"github.com/0xmhha/knowledge-system/pkg/viewerapi"
)

// NewCmd builds the `cks viewer` command group.
func NewCmd() *cobra.Command {
	var dbPath, graphPath, apiURL, staticDir, authTokenFile string
	var port int
	var open, allowRemoteAPI bool

	cmd := &cobra.Command{
		Use:   "viewer",
		Short: "Serve the unified dashboard (graph + vector + ontology + governance UI)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return runViewerWithConfig(ctx, viewerConfig{
				dbPath:         dbPath,
				graphPath:      graphPath,
				apiURL:         apiURL,
				staticDir:      staticDir,
				port:           port,
				open:           open,
				allowRemoteAPI: allowRemoteAPI,
				authTokenFile:  authTokenFile,
			}, cmd.ErrOrStderr())
		},
	}

	cmd.Flags().StringVar(&dbPath, "db", "", "path to v2 SQLite knowledge database (served directly in-process)")
	cmd.Flags().StringVar(&graphPath, "graph", "", "path to v2 SQLite database or directory containing knowledge.db")
	cmd.Flags().StringVar(&apiURL, "api-url", "", "already-running viewer/API base URL (e.g. http://127.0.0.1:8081)")
	cmd.Flags().IntVar(&port, "port", 8080, "dashboard HTTP port")
	cmd.Flags().BoolVar(&open, "open", false, "open browser on start")
	cmd.Flags().StringVar(&staticDir, "static-dir", os.Getenv("CKS_DEV_VIEWER_DIR"), "override embedded static assets directory")
	cmd.Flags().BoolVar(&allowRemoteAPI, "allow-remote-api", false, "allow --api-url to target non-loopback hosts (unsafe on untrusted networks)")
	cmd.Flags().StringVar(&authTokenFile, "auth-token-file", "", "optional path to a 0600 token file (created if missing) protecting HTTP endpoints: browser login password or bearer token")
	cmd.AddCommand(newExportCmd())
	return cmd
}

type viewerConfig struct {
	dbPath         string
	graphPath      string
	apiURL         string
	staticDir      string
	port           int
	open           bool
	allowRemoteAPI bool
	authTokenFile  string
}

func runViewerWithOptions(ctx context.Context, graph, apiURL string, port int, open, allowRemoteAPI bool, stderr io.Writer) error {
	return runViewerWithConfig(ctx, viewerConfig{
		graphPath:      graph,
		apiURL:         apiURL,
		staticDir:      os.Getenv("CKS_DEV_VIEWER_DIR"),
		port:           port,
		open:           open,
		allowRemoteAPI: allowRemoteAPI,
	}, stderr)
}

func runViewerWithConfig(ctx context.Context, cfg viewerConfig, stderr io.Writer) error {
	h, cleanup, desc, err := buildViewerHandler(cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	addr := fmt.Sprintf("127.0.0.1:%d", cfg.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	actualAddr := ln.Addr().String()
	_, _ = fmt.Fprintf(stderr, "cks viewer: dashboard on http://%s (%s)\n", actualAddr, desc)
	if tokenFile := strings.TrimSpace(cfg.authTokenFile); tokenFile != "" {
		_, _ = fmt.Fprintf(stderr, "cks viewer: %s\n", viewerapi.LoginNotice(tokenFile))
	}
	if cfg.open {
		go openBrowser("http://" + actualAddr)
	}

	srv := newViewerHTTPServer(h)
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

func newViewerHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func buildViewerHandler(cfg viewerConfig) (http.Handler, func(), string, error) {
	dbArg := strings.TrimSpace(cfg.dbPath)
	graphArg := strings.TrimSpace(cfg.graphPath)
	apiArg := strings.TrimSpace(cfg.apiURL)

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
	if tokPath := strings.TrimSpace(cfg.authTokenFile); tokPath != "" {
		tok, err := httpguard.LoadOrCreateTokenFile(tokPath)
		if err != nil {
			return nil, func() {}, "", fmt.Errorf("--auth-token-file: %w", err)
		}
		authToken = tok
	}

	if apiArg != "" {
		baseURL, err := httpguard.ValidateLoopbackURL(apiArg, cfg.allowRemoteAPI)
		if err != nil {
			if errors.Is(err, httpguard.ErrNonLoopbackURL) {
				return nil, func() {}, "", fmt.Errorf("--api-url: %w (pass --allow-remote-api to allow non-loopback targets)", err)
			}
			return nil, func() {}, "", fmt.Errorf("--api-url: %w", err)
		}
		h, err := viewerapi.NewProxyHandlerWithAuth(baseURL, cfg.staticDir, authToken)
		if err != nil {
			return nil, func() {}, "", err
		}
		return h, func() {}, "api backend " + baseURL.Redacted(), nil
	}

	resolvedDB, err := resolveDBPath(dbArg)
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
		StaticDir:     cfg.staticDir,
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

func resolveDBPath(raw string) (string, error) {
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

// newExportCmd materializes the embedded dashboard assets onto disk under --out.
func newExportCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Copy the dashboard assets into a static export directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(out) == "" {
				return errors.New("--out is required")
			}
			if err := viewerapi.CopyAssetsTo(out); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "cks viewer export: dashboard assets copied to %s\n", out)
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "static export directory")
	return cmd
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
