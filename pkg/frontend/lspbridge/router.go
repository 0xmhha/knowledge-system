package lspbridge

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

const (
	// DefaultMaxSessions limits concurrent live LSP server processes held open
	// by the lazy LRU Router.
	DefaultMaxSessions = 3
)

var (
	// ErrServerUnavailable is returned when no LSP binary is configured or
	// installed in PATH for the requested language (graceful degradation).
	ErrServerUnavailable = errors.New("lspbridge: language server binary unavailable")
)

// ServerSpec describes how to launch a language server for a language.
type ServerSpec struct {
	Language   string
	Candidates []BinaryCommand
}

// BinaryCommand names an executable and its stdio launch arguments.
type BinaryCommand struct {
	Binary string
	Args   []string
}

// RouterOptions configures a lazy LRU Router.
type RouterOptions struct {
	MaxSessions   int
	IdleTimeout   time.Duration
	Specs         map[string]ServerSpec
	ClientFactory func(ctx context.Context, lang, root string, spec BinaryCommand) (*Client, error)
}

// DefaultServerSpecs returns standard LSP server binary candidates for
// TypeScript/JavaScript, Python, Rust, C/C++, and Java.
//
// Every candidate has a hardened launch profile (see hardenedProfileFor).
// pylsp is deliberately absent: it auto-enables any installed third-party
// plugin (mypy, pylint and others), and those load plugins named in the
// repository's own configuration, which no client setting can switch off.
func DefaultServerSpecs() map[string]ServerSpec {
	return map[string]ServerSpec{
		"ts": {
			Language: "ts",
			Candidates: []BinaryCommand{
				{Binary: "tsgo", Args: []string{"--lsp", "--stdio"}},
				{Binary: "typescript-language-server", Args: []string{"--stdio"}},
			},
		},
		"js": {
			Language: "js",
			Candidates: []BinaryCommand{
				{Binary: "tsgo", Args: []string{"--lsp", "--stdio"}},
				{Binary: "typescript-language-server", Args: []string{"--stdio"}},
			},
		},
		"py": {
			Language: "py",
			Candidates: []BinaryCommand{
				{Binary: "pyright-langserver", Args: []string{"--stdio"}},
				{Binary: "basedpyright-langserver", Args: []string{"--stdio"}},
			},
		},
		"rs": {
			Language: "rs",
			Candidates: []BinaryCommand{
				{Binary: "rust-analyzer", Args: nil},
			},
		},
		"c": {
			Language: "c",
			Candidates: []BinaryCommand{
				{Binary: "clangd", Args: []string{"--background-index=false", "--log=error"}},
			},
		},
		"cpp": {
			Language: "cpp",
			Candidates: []BinaryCommand{
				{Binary: "clangd", Args: []string{"--background-index=false", "--log=error"}},
			},
		},
		"java": {
			Language: "java",
			Candidates: []BinaryCommand{
				{Binary: "jdtls", Args: nil},
			},
		},
	}
}

type sessionKey struct {
	lang string
	root string
}

type sessionEntry struct {
	key      sessionKey
	client   *Client
	lastUsed time.Time
	elem     *list.Element
}

// Router manages lazy, bounded LRU LSP server sessions per (language, root),
// gracefully returning ErrServerUnavailable when binaries are not installed.
type Router struct {
	maxSessions int
	idleTimeout time.Duration
	specs       map[string]ServerSpec
	factory     func(ctx context.Context, lang, root string, cmd BinaryCommand) (*Client, error)

	// disabled is set only by NewDisabledRouter and never changes afterwards.
	disabled bool

	mu           sync.Mutex
	sessions     map[sessionKey]*sessionEntry
	lru          *list.List // front = most recently used, back = least recently used
	peakSessions int
	closed       bool
}

// NewRouter constructs a lazy LRU LSP Router.
func NewRouter(opts RouterOptions) *Router {
	maxSess := opts.MaxSessions
	if maxSess <= 0 {
		maxSess = DefaultMaxSessions
	}
	specs := DefaultServerSpecs()
	for k, v := range opts.Specs {
		specs[normalizeRouterLang(k)] = v
	}
	factory := opts.ClientFactory
	if factory == nil {
		factory = defaultClientFactory
	}
	return &Router{
		maxSessions: maxSess,
		idleTimeout: opts.IdleTimeout,
		specs:       specs,
		factory:     factory,
		sessions:    make(map[sessionKey]*sessionEntry),
		lru:         list.New(),
	}
}

// defaultClientFactory launches cmd through the hardened launch path. The
// pooled child process lifetime is governed by Router.Close and LRU eviction,
// not by ctx, which only bounds the initialize handshake.
func defaultClientFactory(ctx context.Context, _ string, root string, cmd BinaryCommand) (*Client, error) {
	return startHardenedSession(ctx, root, cmd)
}

// Mode reports whether r may launch language servers.
func (r *Router) Mode() Mode {
	if r == nil || r.disabled {
		return ModeOff
	}
	return ModeOn
}

// Available reports whether an LSP binary for lang is installed on PATH. It
// always reports false for a Router built with NewDisabledRouter.
func (r *Router) Available(lang string) (BinaryCommand, bool) {
	if r == nil || r.disabled {
		return BinaryCommand{}, false
	}
	norm := normalizeRouterLang(lang)
	r.mu.Lock()
	spec, ok := r.specs[norm]
	r.mu.Unlock()
	if !ok {
		return BinaryCommand{}, false
	}
	for _, cand := range spec.Candidates {
		if _, err := exec.LookPath(cand.Binary); err == nil {
			return cand, true
		}
	}
	return BinaryCommand{}, false
}

// Session returns an initialized LSP Client for (lang, root), starting it lazily
// and evicting the least-recently-used session if MaxSessions is reached.
func (r *Router) Session(ctx context.Context, lang, root string) (*Client, error) {
	if r == nil {
		return nil, ErrClientClosed
	}
	if r.disabled {
		return nil, ErrDisabled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	normLang := normalizeRouterLang(lang)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	key := sessionKey{lang: normLang, root: absRoot}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClientClosed
	}

	expired := r.evictIdleLocked(time.Now())

	if ent, ok := r.sessions[key]; ok {
		if !ent.client.closed.Load() {
			ent.lastUsed = time.Now()
			r.lru.MoveToFront(ent.elem)
			c := ent.client
			r.mu.Unlock()
			shutdownClients(expired)
			return c, nil
		}
		r.removeLocked(ent)
		// Close the dead session too, so its process group is reaped and its
		// private session directories are removed.
		expired = append(expired, ent.client)
	}

	spec, ok := r.specs[normLang]
	r.mu.Unlock()

	// Shut down any expired idle sessions before launching a new process so live
	// child count stays bounded.
	shutdownClients(expired)

	if !ok || len(spec.Candidates) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrServerUnavailable, lang)
	}

	chosen, err := r.selectCandidate(ctx, normLang, absRoot, spec.Candidates)
	if err != nil {
		return nil, err
	}

	client, err := r.factory(ctx, normLang, absRoot, chosen)
	if err != nil {
		return nil, err
	}

	var evicted []*Client
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = client.Close()
		return nil, ErrClientClosed
	}
	// Re-check race: another goroutine may have created the session while we launched.
	if existing, dup := r.sessions[key]; dup && !existing.client.closed.Load() {
		existing.lastUsed = time.Now()
		r.lru.MoveToFront(existing.elem)
		c := existing.client
		r.mu.Unlock()
		_ = client.Close()
		return c, nil
	}

	for len(r.sessions) >= r.maxSessions {
		back := r.lru.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*sessionEntry)
		r.removeLocked(ent)
		evicted = append(evicted, ent.client)
	}

	ent := &sessionEntry{
		key:      key,
		client:   client,
		lastUsed: time.Now(),
	}
	ent.elem = r.lru.PushFront(ent)
	r.sessions[key] = ent
	if len(r.sessions) > r.peakSessions {
		r.peakSessions = len(r.sessions)
	}
	r.mu.Unlock()

	shutdownClients(evicted)
	return client, nil
}

// EvictIdle closes and removes any cached sessions whose idle duration exceeds
// IdleTimeout, returning the number of evicted sessions.
func (r *Router) EvictIdle() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0
	}
	expired := r.evictIdleLocked(time.Now())
	r.mu.Unlock()

	shutdownClients(expired)
	return len(expired)
}

// ActiveSessions returns the number of currently open LSP sessions.
func (r *Router) ActiveSessions() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// PeakSessions returns the high-water mark of concurrent open LSP sessions
// observed over the lifetime of this Router.
func (r *Router) PeakSessions() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peakSessions
}

// ActiveCount returns the number of active cached sessions.
func (r *Router) ActiveCount() int {
	return r.ActiveSessions()
}

// Close shuts down all active LSP sessions and is idempotent.
func (r *Router) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	var clients []*Client
	for _, ent := range r.sessions {
		clients = append(clients, ent.client)
	}
	r.sessions = make(map[sessionKey]*sessionEntry)
	r.lru.Init()
	r.mu.Unlock()

	var errs []error
	for _, c := range clients {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Router) evictIdleLocked(now time.Time) []*Client {
	if r.idleTimeout <= 0 {
		return nil
	}
	var expired []*Client
	for e := r.lru.Back(); e != nil; {
		prev := e.Prev()
		ent := e.Value.(*sessionEntry)
		if now.Sub(ent.lastUsed) > r.idleTimeout {
			r.removeLocked(ent)
			expired = append(expired, ent.client)
		}
		e = prev
	}
	return expired
}

func shutdownClients(clients []*Client) {
	for _, c := range clients {
		if c != nil {
			_ = c.Close()
		}
	}
}

func (r *Router) removeLocked(ent *sessionEntry) {
	if ent.elem != nil {
		r.lru.Remove(ent.elem)
		ent.elem = nil
	}
	delete(r.sessions, ent.key)
}

func normalizeRouterLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "ts", "tsx", "typescript":
		return "ts"
	case "js", "jsx", "javascript", "mjs", "cjs":
		return "js"
	case "py", "python":
		return "py"
	case "rs", "rust":
		return "rs"
	case "c":
		return "c"
	case "cpp", "c++", "cc", "cxx", "hpp":
		return "cpp"
	case "java":
		return "java"
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

func (r *Router) selectCandidate(ctx context.Context, normLang, absRoot string, candidates []BinaryCommand) (BinaryCommand, error) {
	guard := execguard.NewRepoGuard(absRoot, execguard.UntrustedRoots(ctx)...)
	var inRepoErr error
	for _, cand := range candidates {
		if r.factory == nil {
			continue
		}
		resolved, err := guard.ResolveTool(cand.Binary)
		if err == nil && resolved != "" {
			return cand, nil
		}
		if err != nil && errors.Is(err, execguard.ErrToolInRepository) && inRepoErr == nil {
			inRepoErr = err
		}
	}
	if inRepoErr != nil {
		return BinaryCommand{}, fmt.Errorf("%w: no server binary found for %s: %w", ErrServerUnavailable, normLang, inRepoErr)
	}
	// If custom factory is injected (e.g. unit tests with virtual server binaries),
	// fall back to first candidate so tests do not depend on PATH.
	if len(candidates) > 0 && isCustomFactory(r.factory) {
		return candidates[0], nil
	}
	return BinaryCommand{}, fmt.Errorf("%w: no server binary found for %s", ErrServerUnavailable, normLang)
}

func isCustomFactory(fn func(context.Context, string, string, BinaryCommand) (*Client, error)) bool {
	return fmt.Sprintf("%p", fn) != fmt.Sprintf("%p", defaultClientFactory)
}
