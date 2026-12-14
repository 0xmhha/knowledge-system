package mcpserver

import (
	"context"
	"testing"
	"time"

	mcpgoServer "github.com/mark3labs/mcp-go/server"
)

func TestStartHTTP_ServerTimeoutAndHeaderDefaults(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hs, err := StartHTTP(ctx, mcpgoServer.NewMCPServer("timeout-test", "1.0.0"), HTTPConfig{
		Addr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	defer func() {
		shutCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer sCancel()
		_ = hs.Shutdown(shutCtx)
	}()

	if hs.httpSrv.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want 10s", hs.httpSrv.ReadHeaderTimeout)
	}
	if hs.httpSrv.ReadTimeout != 30*time.Second {
		t.Fatalf("ReadTimeout = %v, want 30s", hs.httpSrv.ReadTimeout)
	}
	if hs.httpSrv.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %v, want 120s", hs.httpSrv.IdleTimeout)
	}
	if hs.httpSrv.MaxHeaderBytes != 1<<20 {
		t.Fatalf("MaxHeaderBytes = %d, want %d", hs.httpSrv.MaxHeaderBytes, 1<<20)
	}
}
