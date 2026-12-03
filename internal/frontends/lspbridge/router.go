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
				{Binary: "pylsp", Args: nil},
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

	mu       sync.Mutex
	sessions map[sessionKey]*sessionEntry
	lru      *list.List // front = most recently used, back = least recently used
	closed   bool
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

func defaultClientFactory(ctx context.Context, _ string, root string, cmd BinaryCommand) (*Client, error) {
	resolved, err := exec.LookPath(cmd.Binary)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrServerUnavailable, cmd.Binary)
	}
	client, err := StartProcessClient(ctx, resolved, cmd.Args, root, nil)
	if err != nil {
		return nil, err
	}
	if _, err := client.Initialize(ctx, PathToURI(root)); err != nil {
		_ = client.Shutdown(context.Background())
		return nil, err
	}
	return client, nil
}

// Available reports whether an LSP binary for lang is installed on PATH.
func (r *Router) Available(lang string) (BinaryCommand, bool) {
	if r == nil {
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

	// Evict any expired idle sessions first.
	if r.idleTimeout > 0 {
		now := time.Now()
		for e := r.lru.Back(); e != nil; {
			prev := e.Prev()
			ent := e.Value.(*sessionEntry)
			if now.Sub(ent.lastUsed) > r.idleTimeout {
				r.removeLocked(ent)
				go func(c *Client) { _ = c.Shutdown(context.Background()) }(ent.client)
			}
			e = prev
		}
	}

	if ent, ok := r.sessions[key]; ok {
		if !ent.client.closed.Load() {
			ent.lastUsed = time.Now()
			r.lru.MoveToFront(ent.elem)
			c := ent.client
			r.mu.Unlock()
			return c, nil
		}
		r.removeLocked(ent)
	}

	spec, ok := r.specs[normLang]
	r.mu.Unlock()
	if !ok || len(spec.Candidates) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrServerUnavailable, lang)
	}

	var (
		chosen  BinaryCommand
		found   bool
		lastErr error
	)
	for _, cand := range spec.Candidates {
		if r.factory != nil {
			if _, err := exec.LookPath(cand.Binary); err == nil {
				chosen = cand
				found = true
				break
			}
		}
	}
	// If custom factory is injected (e.g. unit tests with virtual server binaries),
	// fall back to first candidate so tests do not depend on PATH.
	if !found && len(spec.Candidates) > 0 && isCustomFactory(r.factory) {
		chosen = spec.Candidates[0]
		found = true
	}
	if !found {
		return nil, fmt.Errorf("%w: no server binary found for %s", ErrServerUnavailable, normLang)
	}

	client, err := r.factory(ctx, normLang, absRoot, chosen)
	if err != nil {
		lastErr = err
		return nil, lastErr
	}

	var evicted []*Client
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = client.Shutdown(context.Background())
		return nil, ErrClientClosed
	}
	// Re-check race: another goroutine may have created the session while we launched.
	if existing, dup := r.sessions[key]; dup && !existing.client.closed.Load() {
		existing.lastUsed = time.Now()
		r.lru.MoveToFront(existing.elem)
		c := existing.client
		r.mu.Unlock()
		_ = client.Shutdown(context.Background())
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
	r.mu.Unlock()

	for _, c := range evicted {
		_ = c.Shutdown(context.Background())
	}
	return client, nil
}

// ActiveCount returns the number of active cached sessions.
func (r *Router) ActiveCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// Close shuts down all active LSP sessions.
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

	var firstErr error
	for _, c := range clients {
		if err := c.Shutdown(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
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

func isCustomFactory(fn func(context.Context, string, string, BinaryCommand) (*Client, error)) bool {
	return fmt.Sprintf("%p", fn) != fmt.Sprintf("%p", defaultClientFactory)
}
