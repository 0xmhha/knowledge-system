// Package toolchain provides a process-wide bounded LSP toolchain session pool
// shared across language frontends so concurrent enrichment stays within strict
// subprocess and memory budgets.
package toolchain

import (
	"context"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/frontend/lspbridge"
)

const (
	// DefaultMaxSessions bounds concurrent open LSP server sessions in a Pool.
	DefaultMaxSessions = lspbridge.DefaultMaxSessions

	// DefaultIdleTTL is the default inactivity window after which idle LSP
	// sessions are evicted.
	DefaultIdleTTL = 5 * time.Minute
)

// Options configures a shared ToolchainPool.
type Options struct {
	MaxSessions   int
	IdleTTL       time.Duration
	Specs         map[string]lspbridge.ServerSpec
	ClientFactory func(ctx context.Context, lang, root string, spec lspbridge.BinaryCommand) (*lspbridge.Client, error)
}

// Pool owns a bounded, thread-safe lspbridge.Router shared across language
// frontends and implements io.Closer for deterministic teardown.
type Pool struct {
	maxSessions int
	router      *lspbridge.Router

	closeOnce sync.Once
	closeErr  error
}

// NewPool creates a shared ToolchainPool with sensible production defaults
// (MaxSessions=3, IdleTTL=5m). Pass a negative IdleTTL to disable idle
// eviction.
func NewPool(opts Options) *Pool {
	maxSess := opts.MaxSessions
	if maxSess <= 0 {
		maxSess = DefaultMaxSessions
	}
	idleTTL := opts.IdleTTL
	if idleTTL == 0 {
		idleTTL = DefaultIdleTTL
	} else if idleTTL < 0 {
		idleTTL = 0
	}

	router := lspbridge.NewRouter(lspbridge.RouterOptions{
		MaxSessions:   maxSess,
		IdleTimeout:   idleTTL,
		Specs:         opts.Specs,
		ClientFactory: opts.ClientFactory,
	})
	return &Pool{
		maxSessions: maxSess,
		router:      router,
	}
}

// Router returns the underlying bounded lspbridge.Router.
func (p *Pool) Router() *lspbridge.Router {
	if p == nil {
		return nil
	}
	return p.router
}

// ActiveSessions returns the number of currently open LSP sessions.
func (p *Pool) ActiveSessions() int {
	if p == nil || p.router == nil {
		return 0
	}
	return p.router.ActiveSessions()
}

// PeakSessions returns the high-water mark of concurrent open LSP sessions.
func (p *Pool) PeakSessions() int {
	if p == nil || p.router == nil {
		return 0
	}
	return p.router.PeakSessions()
}

// MaxSessions returns the configured upper bound on concurrent open sessions.
func (p *Pool) MaxSessions() int {
	if p == nil {
		return 0
	}
	return p.maxSessions
}

// Close shuts down the underlying Router and all active LSP sessions. It is
// safe for concurrent calls and idempotent.
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		if p.router != nil {
			p.closeErr = p.router.Close()
		}
	})
	return p.closeErr
}
