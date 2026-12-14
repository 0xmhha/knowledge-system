// Package lspbridge implements a JSON-RPC 2.0 stdio LSP client and a lazy
// LRU multi-language LSP session router with graceful degradation when external
// language server binaries are unavailable.
package lspbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

var (
	// ErrClientClosed is returned when operations are attempted on a closed LSP client.
	ErrClientClosed = errors.New("lspbridge: client closed")
)

// Position represents a 0-based LSP text document position.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range represents an LSP 0-based text range.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location represents an LSP file location.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// DocumentSymbol represents an LSP hierarchical document symbol.
type DocumentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail,omitempty"`
	Kind           int              `json:"kind"`
	Range          Range            `json:"range"`
	SelectionRange Range            `json:"selectionRange"`
	Children       []DocumentSymbol `json:"children,omitempty"`
}

// InitializeResult represents the server response to `initialize`.
type InitializeResult struct {
	Capabilities json.RawMessage `json:"capabilities"`
	ServerInfo   *struct {
		Name    string `json:"name"`
		Version string `json:"version,omitempty"`
	} `json:"serverInfo,omitempty"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("lsp rpc error %d: %s", e.Code, e.Message)
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

// Client is a thread-safe LSP JSON-RPC 2.0 client speaking Content-Length
// framed messages over stdio or pipes.
type Client struct {
	writer io.WriteCloser
	reader io.ReadCloser
	cmd    *exec.Cmd

	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[int64]chan rpcResponse

	nextID atomic.Int64

	closeOnce sync.Once
	closed    atomic.Bool
	done      chan struct{}
	procDone  chan error
	procPID   atomic.Int64

	// launch is fixed at construction and only read afterwards, so readLoop
	// and Initialize may use it without locking.
	launch launchConfig
}

// launchConfig carries the server-specific settings a hardened launch sends
// during the handshake, plus the cleanup that removes its private session
// directories once the process has exited.
type launchConfig struct {
	// initOptions is sent as initialize.initializationOptions when non-nil.
	initOptions map[string]any
	// settings answers workspace/configuration requests and is pushed with
	// workspace/didChangeConfiguration after initialized when non-empty.
	settings map[string]any
	// cleanup runs once after the server process has exited.
	cleanup func()
}

var lspToolchainEnvKeys = []string{
	"HOME",
	"XDG_CACHE_HOME",
	"GOPATH",
	"GOMODCACHE",
	"GOCACHE",
	"GOROOT",
	"CARGO_HOME",
	"RUSTUP_HOME",
	"JAVA_HOME",
	"VIRTUAL_ENV",
	"CONDA_PREFIX",
	"NODE_PATH",
	"NVM_DIR",
	"PYENV_ROOT",
}

var blockedLSPEnvKeys = map[string]struct{}{
	"AWS_SECRET_ACCESS_KEY": {},
	"GITHUB_TOKEN":          {},
	"OPENAI_API_KEY":        {},
	"ANTHROPIC_API_KEY":     {},
	"LD_PRELOAD":            {},
	"DYLD_INSERT_LIBRARIES": {},
	"NODE_OPTIONS":          {},
	"PYTHONPATH":            {},
	"RUSTC_WRAPPER":         {},
	"JAVA_TOOL_OPTIONS":     {},
}

// sanitizedLSPEnv constructs a minimal subprocess environment from
// execguard.DefaultAllowedEnvKeys() plus language toolchain variables required
// by LSP servers, stripping arbitrary caller secrets and loader injections.
func sanitizedLSPEnv() []string {
	allowed := make(map[string]struct{}, len(lspToolchainEnvKeys)+12)
	for _, k := range execguard.DefaultAllowedEnvKeys() {
		if k != "" {
			allowed[k] = struct{}{}
		}
	}
	for _, k := range lspToolchainEnvKeys {
		allowed[k] = struct{}{}
	}

	keys := make([]string, 0, len(allowed))
	for k := range allowed {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, blocked := blockedLSPEnvKeys[strings.ToUpper(k)]; blocked {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func buildLSPEnv(overrides []string) []string {
	if len(overrides) == 0 {
		return sanitizedLSPEnv()
	}
	envMap := make(map[string]string)
	for _, entry := range sanitizedLSPEnv() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			envMap[k] = v
		}
	}
	for _, entry := range overrides {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if _, blocked := blockedLSPEnvKeys[strings.ToUpper(k)]; blocked {
			continue
		}
		envMap[k] = v
	}
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

// StartProcessClient spawns binary with args in workDir and attaches a JSON-RPC
// 2.0 LSP Client to its stdin/stdout pipes.
//
// Deprecated: StartProcessClient launches binary directly in workDir with the
// caller's PATH and without per-server hardening profiles or private session
// directories. For untrusted repositories, use Router with ModeOn (which
// starts servers via startHardenedSession) instead.
func StartProcessClient(ctx context.Context, binary string, args []string, workDir string, env []string) (*Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	configureLSPProcessGroup(cmd)
	cmd.WaitDelay = processWaitDelay
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = buildLSPEnv(env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lspbridge: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("lspbridge: stdout pipe: %w", err)
	}
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("lspbridge: start %s: %w", binary, err)
	}

	return newProcessClient(stdin, stdout, cmd, launchConfig{}), nil
}

func newProcessClient(writer io.WriteCloser, reader io.ReadCloser, cmd *exec.Cmd, launch launchConfig) *Client {
	c := newClient(writer, reader, cmd, launch)
	if cmd != nil && cmd.Process != nil {
		c.procPID.Store(int64(cmd.Process.Pid))
	}
	go func() {
		c.procDone <- cmd.Wait()
		close(c.procDone)
	}()
	return c
}

// NewPipeClient attaches an LSP Client to an existing stdin/stdout pair (useful
// for in-process testing over io.Pipe).
func NewPipeClient(writer io.WriteCloser, reader io.ReadCloser) *Client {
	c := newClient(writer, reader, nil, launchConfig{})
	close(c.procDone)
	return c
}

func newClient(writer io.WriteCloser, reader io.ReadCloser, cmd *exec.Cmd, launch launchConfig) *Client {
	c := &Client{
		writer:   writer,
		reader:   reader,
		cmd:      cmd,
		pending:  make(map[int64]chan rpcResponse),
		done:     make(chan struct{}),
		procDone: make(chan error, 1),
		launch:   launch,
	}
	go c.readLoop()
	return c
}

func (c *Client) readLoop() {
	defer func() {
		// Mark closed before signalling done/failing pending callers so Router.Session
		// never observes a dead session as live and evicts it immediately.
		c.closed.Store(true)
		c.failAllPending(ErrClientClosed)
		close(c.done)
	}()

	br := bufio.NewReaderSize(c.reader, 64*1024)
	for {
		payload, err := ReadFrame(br)
		if err != nil {
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}

		// Server-initiated request (has both method and id). Answer
		// workspace/configuration from the launch settings and everything else
		// with a null result so servers like clangd/jdtls do not stall on
		// capability or config queries.
		if msg.Method != "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
			_ = c.writeFrame(mustMarshalJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result":  c.serverRequestResult(msg.Method, msg.Params),
			}))
			continue
		}

		// Notification (method without id): ignore cleanly.
		if msg.Method != "" {
			continue
		}

		// Response to one of our requests.
		if len(msg.ID) > 0 {
			id, err := parseNumericID(msg.ID)
			if err != nil {
				continue
			}
			c.pendingMu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.pendingMu.Unlock()
			if ch != nil {
				var resp rpcResponse
				if msg.Error != nil {
					resp.err = msg.Error
				} else {
					resp.result = msg.Result
				}
				ch <- resp
			}
		}
	}
}

func (c *Client) failAllPending(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for id, ch := range c.pending {
		ch <- rpcResponse{err: err}
		delete(c.pending, id)
	}
}

// Initialize performs the LSP `initialize` request followed by `initialized`
// notification. A Client started by the hardened launch path also sends its
// server-specific initializationOptions, advertises workspace/configuration
// support, and pushes its settings with workspace/didChangeConfiguration.
func (c *Client) Initialize(ctx context.Context, rootURI string) (InitializeResult, error) {
	capabilities := map[string]any{
		"textDocument": map[string]any{
			"definition": map[string]any{"linkSupport": true},
			"references": map[string]any{},
			"documentSymbol": map[string]any{
				"hierarchicalDocumentSymbolSupport": true,
			},
		},
	}
	hasSettings := len(c.launch.settings) > 0
	if hasSettings {
		capabilities["workspace"] = map[string]any{
			"configuration":          true,
			"didChangeConfiguration": map[string]any{"dynamicRegistration": false},
		}
	}
	params := map[string]any{
		"processId":    os.Getpid(),
		"rootUri":      rootURI,
		"capabilities": capabilities,
	}
	if c.launch.initOptions != nil {
		params["initializationOptions"] = c.launch.initOptions
	}
	raw, err := c.Call(ctx, "initialize", params)
	if err != nil {
		return InitializeResult{}, err
	}
	var res InitializeResult
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &res); err != nil {
			return res, fmt.Errorf("lspbridge: decode initialize result: %w", err)
		}
	}
	if err := c.Notify(ctx, "initialized", map[string]any{}); err != nil {
		return res, err
	}
	if hasSettings {
		if err := c.Notify(ctx, "workspace/didChangeConfiguration", map[string]any{
			"settings": c.launch.settings,
		}); err != nil {
			return res, err
		}
	}
	return res, nil
}

// serverRequestResult returns the reply to a server-initiated request.
func (c *Client) serverRequestResult(method string, params json.RawMessage) any {
	if method != methodWorkspaceConfiguration || len(c.launch.settings) == 0 {
		return nil
	}
	return configurationResult(c.launch.settings, params)
}

// DidOpen sends a `textDocument/didOpen` notification.
func (c *Client) DidOpen(ctx context.Context, uri, languageID string, version int, text string) error {
	return c.Notify(ctx, "textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": languageID,
			"version":    version,
			"text":       text,
		},
	})
}

// Definition sends a `textDocument/definition` request and normalizes Location,
// []Location, and []LocationLink responses into []Location.
func (c *Client) Definition(ctx context.Context, uri string, line, character int) ([]Location, error) {
	raw, err := c.Call(ctx, "textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     Position{Line: line, Character: character},
	})
	if err != nil {
		return nil, err
	}
	return decodeLocations(raw)
}

// References sends a `textDocument/references` request.
func (c *Client) References(ctx context.Context, uri string, line, character int, includeDeclaration bool) ([]Location, error) {
	raw, err := c.Call(ctx, "textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     Position{Line: line, Character: character},
		"context":      map[string]any{"includeDeclaration": includeDeclaration},
	})
	if err != nil {
		return nil, err
	}
	return decodeLocations(raw)
}

// DocumentSymbol sends a `textDocument/documentSymbol` request and normalizes
// both hierarchical DocumentSymbol[] and flat SymbolInformation[] responses.
func (c *Client) DocumentSymbol(ctx context.Context, uri string) ([]DocumentSymbol, error) {
	raw, err := c.Call(ctx, "textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}

	var syms []DocumentSymbol
	if err := json.Unmarshal(trimmed, &syms); err == nil {
		// Check if response was SymbolInformation[] (has Location instead of Range).
		hasAnyRange := false
		for _, s := range syms {
			if s.Range.End.Line > 0 || s.Range.End.Character > 0 || s.SelectionRange.End.Line > 0 || len(s.Children) > 0 {
				hasAnyRange = true
				break
			}
		}
		if hasAnyRange || len(syms) == 0 {
			return syms, nil
		}
	}

	var flat []struct {
		Name     string   `json:"name"`
		Kind     int      `json:"kind"`
		Location Location `json:"location"`
	}
	if err := json.Unmarshal(trimmed, &flat); err != nil {
		return nil, fmt.Errorf("lspbridge: decode documentSymbol: %w", err)
	}
	out := make([]DocumentSymbol, 0, len(flat))
	for _, f := range flat {
		out = append(out, DocumentSymbol{
			Name:           f.Name,
			Kind:           f.Kind,
			Range:          f.Location.Range,
			SelectionRange: f.Location.Range,
		})
	}
	return out, nil
}

// Call sends a JSON-RPC 2.0 request and waits for its correlated response.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c == nil || c.closed.Load() {
		return nil, ErrClientClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	c.pendingMu.Lock()
	if c.closed.Load() {
		c.pendingMu.Unlock()
		return nil, ErrClientClosed
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	reqBytes, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	if err := c.writeFrame(reqBytes); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		return nil, ErrClientClosed
	}
}

// Notify sends a JSON-RPC 2.0 notification without an ID.
func (c *Client) Notify(ctx context.Context, method string, params any) error {
	if c == nil || c.closed.Load() {
		return ErrClientClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	return c.writeFrame(payload)
}

// Close shuts down the LSP client and terminates its process group if needed.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	return c.Shutdown(ctx)
}

// Shutdown sends `shutdown`, `exit`, closes streams, and ensures clean
// process teardown.
func (c *Client) Shutdown(ctx context.Context) error {
	if c == nil {
		return nil
	}
	var shutdownErr error
	c.closeOnce.Do(func() {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
		}
		if !c.closed.Load() {
			_, err := c.Call(ctx, "shutdown", nil)
			if err != nil && !errors.Is(err, ErrClientClosed) {
				shutdownErr = err
			}
			_ = c.Notify(ctx, "exit", nil)
		}
		c.closed.Store(true)
		if c.writer != nil {
			_ = c.writer.Close()
		}
		if c.reader != nil {
			_ = c.reader.Close()
		}
		pid := int(c.procPID.Load())
		if c.cmd != nil && pid > 0 {
			select {
			case <-c.procDone:
				_ = killLSPProcessGroupByPID(pid)
			case <-time.After(750 * time.Millisecond):
				_ = killLSPProcessGroupByPID(pid)
				<-c.procDone
				_ = killLSPProcessGroupByPID(pid)
			}
		}
		<-c.done
		if c.launch.cleanup != nil {
			c.launch.cleanup()
		}
	})
	return shutdownErr
}

func (c *Client) writeFrame(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() || c.writer == nil {
		return ErrClientClosed
	}
	frame := EncodeFrame(payload)
	_, err := c.writer.Write(frame)
	return err
}

// EncodeFrame wraps a JSON-RPC payload with the standard LSP `Content-Length` header.
func EncodeFrame(payload []byte) []byte {
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(payload))
	out := make([]byte, len(header)+len(payload))
	copy(out, header)
	copy(out[len(header):], payload)
	return out
}

const maxLSPFrameBytes = 32 << 20 // 32 MiB

// ReadFrame reads a single `Content-Length: N\r\n\r\n` framed JSON-RPC payload.
func ReadFrame(r *bufio.Reader) ([]byte, error) {
	contentLen := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if contentLen >= 0 {
				break
			}
			continue
		}
		if idx := strings.IndexByte(trimmed, ':'); idx > 0 {
			name := strings.ToLower(strings.TrimSpace(trimmed[:idx]))
			val := strings.TrimSpace(trimmed[idx+1:])
			if name == "content-length" {
				n, err := strconv.Atoi(val)
				if err != nil || n < 0 {
					return nil, fmt.Errorf("lspbridge: invalid Content-Length %q", val)
				}
				if n > maxLSPFrameBytes {
					return nil, fmt.Errorf("lspbridge: Content-Length %d exceeds maximum %d bytes", n, maxLSPFrameBytes)
				}
				contentLen = n
			}
		}
	}
	if contentLen > maxLSPFrameBytes {
		return nil, fmt.Errorf("lspbridge: Content-Length %d exceeds maximum %d bytes", contentLen, maxLSPFrameBytes)
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// PathToURI converts a filesystem path to a `file://` URI.
func PathToURI(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	return u.String()
}

// URIToPath converts a `file://` URI back into a local filesystem path.
func URIToPath(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "file" {
		return rawURI
	}
	return filepath.FromSlash(u.Path)
}

func decodeLocations(raw json.RawMessage) ([]Location, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '{' {
		var single Location
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, err
		}
		if single.URI == "" {
			return nil, nil
		}
		return []Location{single}, nil
	}
	var locs []Location
	if err := json.Unmarshal(trimmed, &locs); err == nil {
		isLocationSlice := false
		for _, l := range locs {
			if l.URI != "" {
				isLocationSlice = true
				break
			}
		}
		if isLocationSlice || len(locs) == 0 {
			return locs, nil
		}
	}
	var links []struct {
		TargetURI            string `json:"targetUri"`
		TargetRange          Range  `json:"targetRange"`
		TargetSelectionRange Range  `json:"targetSelectionRange"`
	}
	if err := json.Unmarshal(trimmed, &links); err != nil {
		return nil, fmt.Errorf("lspbridge: decode locations: %w", err)
	}
	out := make([]Location, 0, len(links))
	for _, lnk := range links {
		if lnk.TargetURI == "" {
			continue
		}
		rng := lnk.TargetSelectionRange
		if rng.End.Line == 0 && rng.End.Character == 0 {
			rng = lnk.TargetRange
		}
		out = append(out, Location{URI: lnk.TargetURI, Range: rng})
	}
	return out, nil
}

func parseNumericID(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, errors.New("empty id")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, err
		}
		return strconv.ParseInt(s, 10, 64)
	}
	return strconv.ParseInt(string(trimmed), 10, 64)
}

func mustMarshalJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
