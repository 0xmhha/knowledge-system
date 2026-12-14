package toolchain

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
)

// TestHelperMockLSPProcess acts as a lightweight real subprocess LSP server
// when invoked with GO_WANT_LSP_HELPER=1.
func TestHelperMockLSPProcess(t *testing.T) {
	if os.Getenv("GO_WANT_LSP_HELPER") != "1" {
		return
	}

	if pidDir := os.Getenv("MOCK_PID_DIR"); pidDir != "" {
		pid := os.Getpid()
		pidFile := filepath.Join(pidDir, fmt.Sprintf("pid-%d.txt", pid))
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(pid)+"\n"), 0o644)
	}

	br := bufio.NewReader(os.Stdin)
	for {
		payload, err := lspbridge.ReadFrame(br)
		if err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}

		var reply any
		switch msg.Method {
		case "initialize":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"capabilities": map[string]any{
						"documentSymbolProvider": true,
					},
					"serverInfo": map[string]any{
						"name":    "mock-helper-lsp",
						"version": "1.0.0",
					},
				},
			}
		case "textDocument/documentSymbol":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  []any{},
			}
		case "shutdown":
			reply = map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  nil,
			}
		case "exit":
			os.Exit(0)
		}

		if reply != nil {
			raw, _ := json.Marshal(reply)
			if _, err := os.Stdout.Write(lspbridge.EncodeFrame(raw)); err != nil {
				os.Exit(0)
			}
		}
	}
}

func TestPool_DefaultsAndNilSafety(t *testing.T) {
	var nilPool *Pool
	if nilPool.Router() != nil || nilPool.ActiveSessions() != 0 || nilPool.PeakSessions() != 0 || nilPool.MaxSessions() != 0 {
		t.Fatal("expected zero values for nil Pool")
	}
	if err := nilPool.Close(); err != nil {
		t.Fatalf("nil Pool.Close() error: %v", err)
	}

	pool := NewPool(Options{})
	defer func() { _ = pool.Close() }()
	if pool.MaxSessions() != DefaultMaxSessions || pool.MaxSessions() != 3 {
		t.Fatalf("MaxSessions() = %d, want 3", pool.MaxSessions())
	}
	if pool.Router() == nil {
		t.Fatal("expected non-nil Router()")
	}
	if pool.ActiveSessions() != 0 || pool.PeakSessions() != 0 {
		t.Fatalf("expected 0 active/peak sessions initially, got %d/%d", pool.ActiveSessions(), pool.PeakSessions())
	}
	var closer io.Closer = pool
	if err := closer.Close(); err != nil {
		t.Fatalf("first Close() failed: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
}

func TestPool_ConcurrentBoundingAcrossSixLanguages(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	pidDir := t.TempDir()
	workDir := t.TempDir()

	pool := NewPool(Options{
		MaxSessions: 3,
		IdleTTL:     5 * time.Minute,
		ClientFactory: func(ctx context.Context, _ string, root string, _ lspbridge.BinaryCommand) (*lspbridge.Client, error) {
			env := []string{
				"GO_WANT_LSP_HELPER=1",
				"MOCK_PID_DIR=" + pidDir,
			}
			//nolint:staticcheck // pool unit test intentionally uses mock helper directly
			c, err := lspbridge.StartProcessClient(
				ctx,
				exe,
				[]string{"-test.run=^TestHelperMockLSPProcess$"},
				root,
				env,
			)
			if err != nil {
				return nil, err
			}
			if _, err := c.Initialize(ctx, lspbridge.PathToURI(root)); err != nil {
				_ = c.Close()
				return nil, err
			}
			return c, nil
		},
	})
	defer func() { _ = pool.Close() }()

	if pool.MaxSessions() != 3 {
		t.Fatalf("MaxSessions() = %d, want 3", pool.MaxSessions())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	langs := []string{"ts", "py", "rs", "c", "cpp", "java"}
	var startWG sync.WaitGroup
	ready := make(chan struct{})
	var doneWG sync.WaitGroup

	for _, lang := range langs {
		startWG.Add(1)
		doneWG.Add(1)
		go func(l string) {
			defer doneWG.Done()
			startWG.Done()
			<-ready

			c, err := pool.Router().Session(ctx, l, workDir)
			if err != nil {
				t.Errorf("Session(%s): %v", l, err)
				return
			}
			if _, err := c.DocumentSymbol(ctx, lspbridge.PathToURI(filepath.Join(workDir, "sample."+l))); err != nil && !errors.Is(err, lspbridge.ErrClientClosed) {
				t.Errorf("DocumentSymbol(%s): %v", l, err)
			}
		}(lang)
	}

	startWG.Wait()
	close(ready)
	doneWG.Wait()

	if peak := pool.PeakSessions(); peak < 1 || peak > 3 {
		t.Fatalf("PeakSessions() = %d, want in [1, 3]", peak)
	}
	if active := pool.ActiveSessions(); active < 1 || active > 3 {
		t.Fatalf("ActiveSessions() = %d, want in [1, 3]", active)
	}

	// Idempotent double-Close under concurrency.
	var closeWG sync.WaitGroup
	for range 4 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			if err := pool.Close(); err != nil {
				t.Errorf("concurrent Close(): %v", err)
			}
		}()
	}
	closeWG.Wait()

	if err := pool.Close(); err != nil {
		t.Fatalf("double Close(): %v", err)
	}
	if got := pool.ActiveSessions(); got != 0 {
		t.Fatalf("ActiveSessions() after Close = %d, want 0", got)
	}

	// Verify 0 leaked child processes.
	entries, err := os.ReadDir(pidDir)
	if err != nil {
		t.Fatalf("ReadDir(pidDir): %v", err)
	}
	if len(entries) < len(langs) {
		t.Fatalf("expected at least %d spawned helper PIDs, got %d", len(langs), len(entries))
	}

	if runtime.GOOS != "windows" {
		for _, ent := range entries {
			data, err := os.ReadFile(filepath.Join(pidDir, ent.Name()))
			if err != nil {
				t.Fatalf("read pid file %s: %v", ent.Name(), err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid pid in %s: %q", ent.Name(), string(data))
			}
			deadline := time.Now().Add(3 * time.Second)
			alive := true
			for time.Now().Before(deadline) {
				if err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); err != nil {
					alive = false
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if alive {
				_ = exec.Command("kill", "-9", strconv.Itoa(pid)).Run()
				t.Fatalf("leaked child LSP process PID %d after Pool.Close()", pid)
			}
		}
	}

	if _, err := pool.Router().Session(ctx, "ts", workDir); !errors.Is(err, lspbridge.ErrClientClosed) {
		t.Fatalf("Session after Close() = %v, want ErrClientClosed", err)
	}
}
