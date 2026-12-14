package rpcplugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

const (
	defaultStartupTimeout  = 10 * time.Second
	defaultCallTimeout     = 30 * time.Second
	defaultShutdownTimeout = 300 * time.Millisecond
	defaultWaitDelay       = 2 * time.Second
	maxStderrCaptureBytes  = 64 * 1024
)

// ProcessPluginConfig configures an isolated out-of-process CKS-EXT-1 plugin.
type ProcessPluginConfig struct {
	Binary         string
	Args           []string
	Dir            string
	StartupTimeout time.Duration
	CallTimeout    time.Duration
	MaxFrameBytes  int
	AllowedEnvKeys []string
	ExtraEnv       map[string]string
	HostBackend    *HostBackend
}

type incomingFrame struct {
	req  *Request
	resp *Response
}

// ProcessPlugin runs an operator-installed CKS-EXT-1 binary in its own
// process group with a sanitized environment allowlist, an explicit working
// directory, a host-bound principal, and bounded process cleanup (this is
// process-level isolation and NOT an OS-level kernel sandbox). It implements
// ext.ImplicitKnowledgeExtractor.
type ProcessPlugin struct {
	cfg           ProcessPluginConfig
	manifest      ext.ExtensionManifest
	principal     string
	workDirTemp   string
	cmd           *exec.Cmd
	host          *HostServer
	maxFrameBytes int
	callTimeout   time.Duration

	writeMu     sync.Mutex
	stdin       io.WriteCloser
	stdinClosed bool

	callMu     sync.Mutex
	nextID     atomic.Int64
	msgCh      chan incomingFrame
	readerDone chan struct{}
	readErrMu  sync.Mutex
	readErr    error

	waitDone  chan struct{}
	waitErrMu sync.Mutex
	waitErr   error

	stderrBuf *cappedTailBuffer
	runCtx    context.Context
	runCancel context.CancelFunc
	stopCh    chan struct{}
	stopOnce  sync.Once
	closeOnce sync.Once
	closeErr  error
}

// Compile-time contract assertion.
var _ ext.ImplicitKnowledgeExtractor = (*ProcessPlugin)(nil)

// StartProcessPlugin launches cfg.Binary with a sanitized environment and
// process-group isolation, then performs ext.manifest verification (fail-closed).
func StartProcessPlugin(ctx context.Context, cfg ProcessPluginConfig) (*ProcessPlugin, error) {
	if strings.TrimSpace(cfg.Binary) == "" {
		return nil, errors.New("rpcplugin: plugin binary is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	startupTimeout := cfg.StartupTimeout
	if startupTimeout <= 0 {
		startupTimeout = defaultStartupTimeout
	}
	callTimeout := cfg.CallTimeout
	if callTimeout <= 0 {
		callTimeout = defaultCallTimeout
	}
	maxBytes := cfg.MaxFrameBytes
	if maxBytes <= 0 {
		maxBytes = MaxFrameBytes
	}

	workDir, workDirTemp, err := resolvePluginWorkDir(cfg.Dir, cfg.Binary)
	if err != nil {
		return nil, fmt.Errorf("rpcplugin: resolve plugin working dir: %w", err)
	}
	cleanupWorkDir := func() {
		if workDirTemp != "" {
			_ = os.RemoveAll(workDirTemp)
		}
	}

	binaryHash := ComputeBinarySHA256(cfg.Binary)

	cmd := exec.Command(cfg.Binary, cfg.Args...)
	cmd.Dir = workDir
	cmd.WaitDelay = defaultWaitDelay
	cmd.Env = buildSanitizedEnv(cfg.AllowedEnvKeys, cfg.ExtraEnv)
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupWorkDir()
		return nil, fmt.Errorf("rpcplugin: open stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cleanupWorkDir()
		return nil, fmt.Errorf("rpcplugin: open stdout pipe: %w", err)
	}
	stderrBuf := &cappedTailBuffer{limit: maxStderrCaptureBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cleanupWorkDir()
		return nil, fmt.Errorf("rpcplugin: start plugin: %w", err)
	}

	var host *HostServer
	if cfg.HostBackend != nil {
		host = NewHostServer(*cfg.HostBackend, HostOptions{
			MaxFrameBytes:  maxBytes,
			PluginBinary:   cfg.Binary,
			BoundPrincipal: FormatPluginPrincipal("unverified", binaryHash),
		})
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	p := &ProcessPlugin{
		cfg:           cfg,
		workDirTemp:   workDirTemp,
		cmd:           cmd,
		host:          host,
		maxFrameBytes: maxBytes,
		callTimeout:   callTimeout,
		stdin:         stdin,
		msgCh:         make(chan incomingFrame, 16),
		readerDone:    make(chan struct{}),
		waitDone:      make(chan struct{}),
		runCtx:        runCtx,
		runCancel:     runCancel,
		stopCh:        make(chan struct{}),
		stderrBuf:     stderrBuf,
	}

	go p.waitLoop()
	go p.readLoop(stdout)

	startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	var manifest ext.ExtensionManifest
	if err := p.call(startCtx, MethodPluginManifest, struct{}{}, &manifest); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("rpcplugin: handshake manifest failed: %w", err)
	}
	if err := manifest.Validate(); err != nil {
		_ = p.Close()
		return nil, fmt.Errorf("rpcplugin: invalid plugin manifest: %w", err)
	}
	if !manifest.HasCapability(ext.CapProposeOnly) {
		_ = p.Close()
		return nil, fmt.Errorf("rpcplugin: plugin %q must declare capability %q", manifest.Name, ext.CapProposeOnly)
	}
	p.manifest = manifest
	p.principal = FormatPluginPrincipal(manifest.Name, binaryHash)
	if p.host != nil {
		p.host.SetBoundPrincipal(p.principal)
	}

	return p, nil
}

// Principal returns the host-assigned plugin principal ("ext:<manifestName>@<binarySHA256[:12]>").
func (p *ProcessPlugin) Principal() string {
	if p == nil {
		return ""
	}
	return p.principal
}

// Manifest returns the verified CKS-EXT-1 manifest reported on startup.
func (p *ProcessPlugin) Manifest() ext.ExtensionManifest {
	if p == nil {
		return ext.ExtensionManifest{}
	}
	return p.manifest
}

// Extract invokes ext.extract on the isolated child process and returns
// candidate proposals (which remain unverified until passed to ProposalSink).
func (p *ProcessPlugin) Extract(ctx context.Context, bundle ext.EvidenceBundle) ([]ext.KnowledgeProposal, error) {
	if p == nil {
		return nil, errors.New("rpcplugin: plugin is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, p.callTimeout)
	defer cancel()
	if p.runCtx != nil {
		stopAfter := context.AfterFunc(p.runCtx, cancel)
		defer stopAfter()
	}

	var out struct {
		Proposals []ext.KnowledgeProposal `json:"proposals"`
	}
	if err := p.call(callCtx, MethodPluginExtract, bundle, &out); err != nil {
		return nil, err
	}
	for i := range out.Proposals {
		out.Proposals[i].ActiveInRetrieval = false
	}
	return out.Proposals, nil
}

// Close sends a best-effort ext.shutdown notification when no call holds callMu,
// unblocks any in-flight call or reader, closes stdin, and forcibly terminates
// the child process group if it has not exited promptly.
func (p *ProcessPlugin) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		if p.callMu.TryLock() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			var ignored json.RawMessage
			_ = p.callLocked(shutCtx, MethodPluginShutdown, struct{}{}, &ignored)
			cancel()
			p.callMu.Unlock()
		}

		p.stop()
		p.closeStdin()

		timer := time.NewTimer(defaultShutdownTimeout)
		defer timer.Stop()

		select {
		case <-p.waitDone:
		case <-timer.C:
			if kerr := killProcessGroup(p.cmd); kerr != nil {
				p.closeErr = kerr
			}
			<-p.waitDone
		}
		<-p.readerDone
		if p.workDirTemp != "" {
			_ = os.RemoveAll(p.workDirTemp)
		}
	})
	return p.closeErr
}

func (p *ProcessPlugin) stop() {
	p.stopOnce.Do(func() {
		if p.runCancel != nil {
			p.runCancel()
		}
		if p.stopCh != nil {
			close(p.stopCh)
		}
	})
}

func (p *ProcessPlugin) waitLoop() {
	err := p.cmd.Wait()
	p.waitErrMu.Lock()
	p.waitErr = err
	p.waitErrMu.Unlock()
	close(p.waitDone)
}

func (p *ProcessPlugin) readLoop(stdout io.Reader) {
	defer close(p.readerDone)
	defer close(p.msgCh)

	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := ReadMessage(br, p.maxFrameBytes)
		if err != nil {
			p.readErrMu.Lock()
			p.readErr = err
			p.readErrMu.Unlock()
			return
		}

		var probe struct {
			Method string `json:"method"`
		}
		if uerr := json.Unmarshal(line, &probe); uerr != nil {
			p.readErrMu.Lock()
			p.readErr = fmt.Errorf("rpcplugin: malformed frame from plugin: %w", uerr)
			p.readErrMu.Unlock()
			return
		}

		if probe.Method != "" {
			var req Request
			if uerr := json.Unmarshal(line, &req); uerr != nil {
				p.readErrMu.Lock()
				p.readErr = fmt.Errorf("rpcplugin: malformed request from plugin: %w", uerr)
				p.readErrMu.Unlock()
				return
			}
			select {
			case p.msgCh <- incomingFrame{req: &req}:
			case <-p.stopCh:
				return
			}
			continue
		}

		var resp Response
		if uerr := json.Unmarshal(line, &resp); uerr != nil {
			p.readErrMu.Lock()
			p.readErr = fmt.Errorf("rpcplugin: malformed response from plugin: %w", uerr)
			p.readErrMu.Unlock()
			return
		}
		select {
		case p.msgCh <- incomingFrame{resp: &resp}:
		case <-p.stopCh:
			return
		}
	}
}

func (p *ProcessPlugin) call(ctx context.Context, method string, params any, resultDst any) error {
	select {
	case <-p.stopCh:
		return errors.New("rpcplugin: plugin closed")
	default:
	}

	p.callMu.Lock()
	defer p.callMu.Unlock()

	return p.callLocked(ctx, method, params, resultDst)
}

func (p *ProcessPlugin) callLocked(ctx context.Context, method string, params any, resultDst any) error {
	select {
	case <-p.stopCh:
		return errors.New("rpcplugin: plugin closed")
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	reqID := strconv.FormatInt(p.nextID.Add(1), 10)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("rpcplugin: marshal %s params: %w", method, err)
		}
		rawParams = b
	}
	req := Request{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage(reqID),
		Method:  method,
		Params:  rawParams,
	}

	if err := p.writeFrame(req); err != nil {
		return err
	}

	for {
		select {
		case <-p.stopCh:
			return errors.New("rpcplugin: plugin closed")
		default:
		}
		select {
		case <-p.stopCh:
			return errors.New("rpcplugin: plugin closed")
		case <-ctx.Done():
			return ctx.Err()
		case frame, ok := <-p.msgCh:
			if !ok {
				return p.terminalReadError(method)
			}
			if frame.req != nil {
				if err := p.handleHostFrame(ctx, frame.req); err != nil {
					return err
				}
				continue
			}
			if frame.resp == nil || !jsonIDEqual(frame.resp.ID, req.ID) {
				continue
			}
			if frame.resp.Error != nil {
				return frame.resp.Error
			}
			if resultDst != nil && len(bytes.TrimSpace(frame.resp.Result)) > 0 {
				if err := json.Unmarshal(frame.resp.Result, resultDst); err != nil {
					return fmt.Errorf("rpcplugin: unmarshal %s result: %w", method, err)
				}
			}
			return nil
		}
	}
}

func (p *ProcessPlugin) handleHostFrame(ctx context.Context, req *Request) error {
	var resp Response
	if p.host != nil {
		hostCtx := ctx
		if p.runCtx != nil {
			var cancelHost context.CancelFunc
			hostCtx, cancelHost = context.WithCancel(ctx)
			stopAfter := context.AfterFunc(p.runCtx, cancelHost)
			resp = p.host.HandleRequest(hostCtx, *req)
			stopAfter()
			cancelHost()
		} else {
			resp = p.host.HandleRequest(hostCtx, *req)
		}
	} else {
		resp = errorResponse(req.ID, CodeMethodNotFound, "method not found", nil)
	}
	return p.writeFrame(resp)
}

func (p *ProcessPlugin) writeFrame(v any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.stdinClosed || p.stdin == nil {
		return errors.New("rpcplugin: plugin stdin closed")
	}
	return WriteMessageWithLimit(p.stdin, v, p.maxFrameBytes)
}

func (p *ProcessPlugin) closeStdin() {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if !p.stdinClosed && p.stdin != nil {
		_ = p.stdin.Close()
		p.stdinClosed = true
	}
}

func (p *ProcessPlugin) terminalReadError(method string) error {
	p.readErrMu.Lock()
	rerr := p.readErr
	p.readErrMu.Unlock()

	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return fmt.Errorf("rpcplugin: %s: %w", method, rerr)
	}
	if p.waitDone != nil {
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-p.waitDone:
		case <-p.stopCh:
		case <-timer.C:
		}
		timer.Stop()
	}
	stderr := strings.TrimSpace(p.stderrBuf.String())
	if stderr != "" {
		return fmt.Errorf("rpcplugin: %s closed unexpectedly: %s", method, stderr)
	}
	return fmt.Errorf("rpcplugin: %s: plugin closed stream", method)
}

func jsonIDEqual(a, b json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
}

func buildSanitizedEnv(allowedKeys []string, extraEnv map[string]string) []string {
	keys := allowedKeys
	if keys == nil {
		keys = execguard.DefaultAllowedEnvKeys()
	}
	envMap := make(map[string]string, len(keys)+len(extraEnv))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			envMap[k] = v
		}
	}
	for k, v := range extraEnv {
		if k == "" {
			continue
		}
		envMap[k] = v
	}

	sortedKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)

	env := make([]string, 0, len(sortedKeys))
	for _, k := range sortedKeys {
		env = append(env, k+"="+envMap[k])
	}
	return env
}

// RunExtractorWithQuarantine executes extractor.Extract and routes every
// returned KnowledgeProposal strictly through sink.Submit, guaranteeing
// ActiveInRetrieval=false and Sanitizer inspection before persistence.
func RunExtractorWithQuarantine(
	ctx context.Context,
	extractor ext.ImplicitKnowledgeExtractor,
	bundle ext.EvidenceBundle,
	sink ext.ProposalSink,
) ([]ext.ProposalReceipt, error) {
	if extractor == nil {
		return nil, errors.New("rpcplugin: extractor is nil")
	}
	if sink == nil {
		return nil, errors.New("rpcplugin: proposal sink is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	proposals, err := extractor.Extract(ctx, bundle)
	if err != nil {
		return nil, err
	}

	proposer := FormatPluginPrincipal(extractor.Manifest().Name, ComputeBinarySHA256(extractor.Manifest().Name))
	if bound, ok := extractor.(interface{ Principal() string }); ok {
		if bp := strings.TrimSpace(bound.Principal()); bp != "" {
			proposer = bp
		}
	}
	receipts := make([]ext.ProposalReceipt, 0, len(proposals))
	var errs []error
	for _, prop := range proposals {
		prop.ActiveInRetrieval = false
		receipt, submitErr := sink.Submit(ctx, proposer, prop)
		receipts = append(receipts, receipt)
		if submitErr != nil {
			errs = append(errs, submitErr)
		}
	}
	return receipts, errors.Join(errs...)
}

func resolvePluginWorkDir(cfgDir, binary string) (workDir string, tempDir string, err error) {
	if trimmed := strings.TrimSpace(cfgDir); trimmed != "" {
		return trimmed, "", nil
	}
	tmp, merr := os.MkdirTemp("", "cks-rpcplugin-*")
	if merr == nil {
		_ = os.Chmod(tmp, 0o700)
		return tmp, tmp, nil
	}
	if absBin, aerr := filepath.Abs(binary); aerr == nil {
		return filepath.Dir(absBin), "", nil
	}
	return os.TempDir(), "", nil
}

type cappedTailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *cappedTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 || b.limit <= 0 {
		return n, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n >= b.limit {
		b.buf = append(b.buf[:0], p[n-b.limit:]...)
		return n, nil
	}
	if len(b.buf)+n > b.limit {
		drop := len(b.buf) + n - b.limit
		copy(b.buf, b.buf[drop:])
		b.buf = append(b.buf[:len(b.buf)-drop], p...)
		return n, nil
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *cappedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
