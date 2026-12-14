package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	mcpgoServer "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/pkg/security/httpguard"
)

const (
	defaultHTTPAddr             = "127.0.0.1:0"
	defaultEndpointPath         = "/mcp"
	defaultReadHeaderTimeout    = 10 * time.Second
	defaultReadTimeout          = 30 * time.Second
	defaultIdleTimeout          = 120 * time.Second
	defaultShutdownTimeout      = 5 * time.Second
	defaultMaxHTTPBodyBytes     = 16 << 20
	defaultMaxHeaderBytes       = 1 << 20
	defaultMaxConcurrentStreams = 64
)

// ServeStdio serves srv over the provided stdin/stdout streams until ctx is
// cancelled or in reaches EOF.
func ServeStdio(ctx context.Context, srv *mcpgoServer.MCPServer, in io.Reader, out io.Writer) error {
	if srv == nil {
		return errors.New("mcpserver: nil MCPServer")
	}
	if in == nil || out == nil {
		return errors.New("mcpserver: nil stdio stream")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	err := mcpgoServer.NewStdioServer(srv).Listen(sessionCtx, in, out)
	if err != nil && (ctx.Err() == nil || !errors.Is(err, ctx.Err())) {
		return fmt.Errorf("mcpserver: serve stdio: %w", err)
	}
	return nil
}

// HTTPConfig configures the loopback-only Streamable HTTP/SSE MCP listener.
type HTTPConfig struct {
	Addr                 string
	EndpointPath         string
	ReadHeaderTimeout    time.Duration
	ReadTimeout          time.Duration
	IdleTimeout          time.Duration
	ShutdownTimeout      time.Duration
	MaxConcurrentStreams int
	AllowedOrigins       []string
	AuthToken            string
}

// HTTPServer manages a running loopback Streamable HTTP/SSE MCP server.
type HTTPServer struct {
	httpSrv      *http.Server
	streamSrv    *mcpgoServer.StreamableHTTPServer
	boundAddr    string
	endpointPath string
	shutdownTim  time.Duration

	cancel   context.CancelFunc
	done     chan struct{}
	errMu    sync.Mutex
	serveErr error
	stopOnce sync.Once
}

// BoundAddr returns the bound host:port address (immediately valid after StartHTTP).
func (s *HTTPServer) BoundAddr() string {
	if s == nil {
		return ""
	}
	return s.boundAddr
}

// EndpointURL returns the full http://host:port/endpoint URL for Streamable HTTP clients.
func (s *HTTPServer) EndpointURL() string {
	if s == nil || s.boundAddr == "" {
		return ""
	}
	return "http://" + s.boundAddr + s.endpointPath
}

// Shutdown gracefully stops the HTTP listener and MCP Streamable HTTP server,
// waiting until all serve goroutines exit.
func (s *HTTPServer) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), s.shutdownTim)
		defer cancel()
	}

	var shutdownErr error
	s.stopOnce.Do(func() {
		s.cancel()
		if err := s.httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			shutdownErr = err
			_ = s.httpSrv.Close()
		}
		if err := s.streamSrv.Shutdown(ctx); err != nil && !errors.Is(err, context.Canceled) && shutdownErr == nil {
			shutdownErr = err
		}
	})

	<-s.done
	return shutdownErr
}

// Wait blocks until the server exits and returns any non-graceful serve error.
func (s *HTTPServer) Wait() error {
	if s == nil {
		return nil
	}
	<-s.done
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.serveErr
}

// StartHTTP validates that cfg.Addr is strictly loopback, binds the TCP socket
// synchronously so BoundAddr() is race-free, and serves srv over Streamable HTTP/SSE
// wrapped with httpguard.WrapLocalServer. Cancelling ctx initiates graceful shutdown.
func StartHTTP(ctx context.Context, srv *mcpgoServer.MCPServer, cfg HTTPConfig) (*HTTPServer, error) {
	if srv == nil {
		return nil, errors.New("mcpserver: nil MCPServer")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		addr = defaultHTTPAddr
	}
	if _, _, err := net.SplitHostPort(addr); err != nil || !httpguard.IsLoopbackHost(addr) {
		return nil, fmt.Errorf("mcpserver: HTTP addr %q must be a strictly loopback host:port (e.g. 127.0.0.1:0)", addr)
	}

	endpointPath := strings.TrimSpace(cfg.EndpointPath)
	if endpointPath == "" {
		endpointPath = defaultEndpointPath
	}
	if !strings.HasPrefix(endpointPath, "/") {
		endpointPath = "/" + endpointPath
	}

	readHdrTimeout := cfg.ReadHeaderTimeout
	if readHdrTimeout <= 0 {
		readHdrTimeout = defaultReadHeaderTimeout
	}
	readTimeout := cfg.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = defaultReadTimeout
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
	}
	shutdownTimeout := cfg.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("mcpserver: listen %q: %w", addr, err)
	}

	streamSrv := mcpgoServer.NewStreamableHTTPServer(srv, mcpgoServer.WithEndpointPath(endpointPath))
	guardedHandler := buildGuardedHTTPHandler(streamSrv, endpointPath, cfg)

	runCtx, cancel := context.WithCancel(ctx)
	httpSrv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           guardedHandler,
		ReadHeaderTimeout: readHdrTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
		BaseContext: func(net.Listener) context.Context {
			return runCtx
		},
	}

	hs := &HTTPServer{
		httpSrv:      httpSrv,
		streamSrv:    streamSrv,
		boundAddr:    ln.Addr().String(),
		endpointPath: endpointPath,
		shutdownTim:  shutdownTimeout,
		cancel:       cancel,
		done:         make(chan struct{}),
	}

	go func() {
		defer close(hs.done)
		err := httpSrv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			hs.errMu.Lock()
			hs.serveErr = fmt.Errorf("mcpserver: serve http on %q: %w", hs.boundAddr, err)
			hs.errMu.Unlock()
		}
		cancel()
	}()

	go func() {
		<-runCtx.Done()
		sCtx, sCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer sCancel()
		_ = hs.Shutdown(sCtx)
	}()

	return hs, nil
}

// ServeHTTP starts the loopback Streamable HTTP/SSE server and blocks until
// ctx is cancelled and graceful shutdown completes.
func ServeHTTP(ctx context.Context, srv *mcpgoServer.MCPServer, cfg HTTPConfig) error {
	hs, err := StartHTTP(ctx, srv, cfg)
	if err != nil {
		return err
	}
	return hs.Wait()
}

func allowedOriginsMiddleware(next http.Handler, allowedOrigins []string) http.Handler {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if trimmed := strings.ToLower(strings.TrimSpace(o)); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			if len(origins) != 1 {
				http.Error(w, "forbidden: origin not allowed", http.StatusForbidden)
				return
			}
			norm := strings.ToLower(strings.TrimSpace(origins[0]))
			if _, ok := allowed[norm]; !ok {
				http.Error(w, "forbidden: origin not allowed", http.StatusForbidden)
				return
			}
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

func maxBytesMiddleware(next http.Handler, maxBytes int64) http.Handler {
	if maxBytes <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			if r.ContentLength > maxBytes {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}
		if next != nil {
			next.ServeHTTP(w, r)
		}
	})
}

func buildGuardedHTTPHandler(streamSrv http.Handler, endpointPath string, cfg HTTPConfig) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.Handle(endpointPath, streamSrv)
	if endpointPath != "/" {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			streamSrv.ServeHTTP(w, r)
		})
	}

	maxConcurrent := cfg.MaxConcurrentStreams
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentStreams
	}

	var innerHandler http.Handler = mux
	innerHandler = maxBytesMiddleware(innerHandler, defaultMaxHTTPBodyBytes)
	innerHandler = concurrencyLimitMiddleware(innerHandler, maxConcurrent)
	if len(cfg.AllowedOrigins) > 0 {
		innerHandler = allowedOriginsMiddleware(innerHandler, cfg.AllowedOrigins)
	}
	if cfg.AuthToken != "" {
		innerHandler = httpguard.BearerTokenAuth(cfg.AuthToken)(innerHandler)
	}
	return httpguard.WrapLocalServer(innerHandler)
}

func concurrencyLimitMiddleware(next http.Handler, maxConcurrent int) http.Handler {
	if maxConcurrent <= 0 {
		return next
	}
	sem := make(chan struct{}, maxConcurrent)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			if next != nil {
				next.ServeHTTP(w, r)
			}
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many concurrent requests", http.StatusTooManyRequests)
		}
	})
}
