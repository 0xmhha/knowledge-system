package treesitter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/scope"
)

const (
	// DefaultLargeFileBytes is the threshold above which parses acquire the
	// bounded heavyGate concurrency semaphore (256 KiB).
	DefaultLargeFileBytes = 256 * 1024

	// DefaultMaxParsersPerLang bounds concurrent parser instances per grammar.
	DefaultMaxParsersPerLang = 8

	// DefaultHeavyGateLimit bounds concurrent large-file (>256 KiB) parses.
	DefaultHeavyGateLimit = 2

	// DefaultParseTimeout bounds single-file parse execution to prevent pathological
	// inputs or minified bundles from stalling the indexer.
	DefaultParseTimeout = 5 * time.Second

	// MinifiedLineBytes is the single-line byte threshold used by
	// IsMinifiedOrGenerated to classify minified bundles.
	MinifiedLineBytes = scope.MinifiedLineBytes
)

var (
	// ErrPoolClosed is returned when Parse or ParseWith is called after Pool.Close.
	ErrPoolClosed = errors.New("treesitter: parser pool closed")

	// ErrUnsupportedGrammar is returned when a grammar is not registered in the pool.
	ErrUnsupportedGrammar = errors.New("treesitter: unsupported grammar")

	// ErrParseTimedOut is returned when parsing aborts due to timeout or nil tree.
	ErrParseTimedOut = errors.New("treesitter: parse aborted or timed out")
)

// PoolOptions configures a crash-isolated CST Parser Pool.
type PoolOptions struct {
	MaxParsersPerLang int
	HeavyGateLimit    int
	LargeFileBytes    int
	DefaultTimeout    time.Duration
	Backend           CSTBackend
}

// PoolOption customizes PoolOptions passed to NewPool.
type PoolOption func(*PoolOptions)

// WithCSTBackend injects an external CSTBackend (such as an optional CGO
// adapter) into PoolOptions. When unset, NewPool uses NewPureGoTSBackend().
func WithCSTBackend(backend CSTBackend) PoolOption {
	return func(o *PoolOptions) {
		if backend != nil {
			o.Backend = backend
		}
	}
}

// DefaultPoolOptions returns production defaults for Pool.
func DefaultPoolOptions() PoolOptions {
	return PoolOptions{
		MaxParsersPerLang: DefaultMaxParsersPerLang,
		HeavyGateLimit:    DefaultHeavyGateLimit,
		LargeFileBytes:    DefaultLargeFileBytes,
		DefaultTimeout:    DefaultParseTimeout,
	}
}

type langBucket struct {
	lang string
	sem  chan struct{}
	mu   sync.Mutex
	idle []CSTParser
}

// Pool manages bounded, reusable CSTParser instances per grammar with
// heavy-file concurrency gating, per-parse timeout cancellation, and panic
// recovery (crash isolation).
type Pool struct {
	opts      PoolOptions
	backend   CSTBackend
	heavyGate chan struct{}
	buckets   map[string]*langBucket

	mu     sync.RWMutex
	closed bool

	// testHook is an optional callback invoked under panic recovery inside
	// parseInternal for deterministic crash-isolation unit testing.
	testHook func(lang string, src []byte)
}

// NewPool creates a new CST Pool with the supplied options (or defaults for
// zero-valued fields) and optional PoolOption modifiers.
func NewPool(opts PoolOptions, extra ...PoolOption) *Pool {
	for _, fn := range extra {
		if fn != nil {
			fn(&opts)
		}
	}

	def := DefaultPoolOptions()
	if opts.MaxParsersPerLang <= 0 {
		opts.MaxParsersPerLang = def.MaxParsersPerLang
	}
	if opts.HeavyGateLimit <= 0 {
		opts.HeavyGateLimit = def.HeavyGateLimit
	}
	if opts.LargeFileBytes <= 0 {
		opts.LargeFileBytes = def.LargeFileBytes
	}
	if opts.DefaultTimeout <= 0 {
		opts.DefaultTimeout = def.DefaultTimeout
	}
	if opts.Backend == nil {
		opts.Backend = NewPureGoTSBackend()
	}

	grammars := []string{"ts", "tsx", "js", "jsx"}
	buckets := make(map[string]*langBucket, len(grammars))
	for _, name := range grammars {
		if opts.Backend.Supports(name) {
			buckets[name] = &langBucket{
				lang: name,
				sem:  make(chan struct{}, opts.MaxParsersPerLang),
			}
		}
	}

	return &Pool{
		opts:      opts,
		backend:   opts.Backend,
		heavyGate: make(chan struct{}, opts.HeavyGateLimit),
		buckets:   buckets,
	}
}

// Close releases all idle cached parsers and marks the pool closed.
func (p *Pool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()

	for _, b := range p.buckets {
		b.mu.Lock()
		for _, parser := range b.idle {
			if parser != nil {
				parser.Close()
			}
		}
		b.idle = nil
		b.mu.Unlock()
	}
}

// Supports reports whether lang maps to a grammar supported by the pool.
func (p *Pool) Supports(lang string) bool {
	if p == nil {
		return false
	}
	_, ok := p.buckets[normalizePoolGrammar(lang)]
	return ok
}

// Parse parses src using a pooled parser for lang under timeout & panic
// isolation. Callers MUST invoke tree.Close() when done.
func (p *Pool) Parse(ctx context.Context, lang string, src []byte) (*Tree, error) {
	var out *Tree
	err := p.parseInternal(ctx, lang, src, false, func(t *Tree) error {
		out = t
		return nil
	})
	if err != nil {
		if out != nil {
			out.Close()
		}
		return nil, err
	}
	return out, nil
}

// ParseWith parses src using a pooled parser for lang, invokes fn(tree), and
// guarantees tree.Close() and crash isolation (recovering panics inside both
// parsing and fn).
func (p *Pool) ParseWith(ctx context.Context, lang string, src []byte, fn func(*Tree) error) error {
	if fn == nil {
		return errors.New("treesitter: ParseWith callback must not be nil")
	}
	return p.parseInternal(ctx, lang, src, true, fn)
}

func (p *Pool) parseInternal(
	ctx context.Context,
	lang string,
	src []byte,
	closeTreeAfterFn bool,
	fn func(*Tree) error,
) (retErr error) {
	if p == nil {
		return ErrPoolClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	p.mu.RLock()
	closed := p.closed
	hook := p.testHook
	p.mu.RUnlock()
	if closed {
		return ErrPoolClosed
	}

	norm := normalizePoolGrammar(lang)
	bucket, ok := p.buckets[norm]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnsupportedGrammar, lang)
	}

	// Enforce heavyGate concurrency bound for large files (>256 KiB).
	if len(src) >= p.opts.LargeFileBytes {
		select {
		case p.heavyGate <- struct{}{}:
			defer func() { <-p.heavyGate }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Acquire per-grammar concurrency slot.
	select {
	case bucket.sem <- struct{}{}:
		defer func() { <-bucket.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	parser, err := p.acquireParser(bucket)
	if err != nil {
		return err
	}

	panicked := false
	defer func() {
		if panicked {
			// Discard potentially corrupted parser instead of returning it to pool.
			parser.Close()
			return
		}
		p.releaseParser(bucket, parser)
	}()

	timeout := p.opts.DefaultTimeout
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		if rem := time.Until(deadline); rem <= 0 {
			return context.DeadlineExceeded
		} else if rem < timeout {
			timeout = rem
		}
	}
	parseCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	defer func() {
		if r := recover(); r != nil {
			panicked = true
			retErr = fmt.Errorf("treesitter: recovered panic (%s): %v", norm, r)
		}
	}()

	if hook != nil {
		hook(norm, src)
	}

	tree, parseErr := parser.Parse(parseCtx, src)
	if parseErr != nil {
		if tree != nil {
			tree.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if parseCtx.Err() != nil {
			return fmt.Errorf("%w: %v", ErrParseTimedOut, parseErr)
		}
		return parseErr
	}
	if tree == nil {
		if err := parseCtx.Err(); err != nil {
			return fmt.Errorf("%w: %v", ErrParseTimedOut, err)
		}
		return ErrParseTimedOut
	}
	if err := parseCtx.Err(); err != nil {
		tree.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrParseTimedOut, err)
	}

	if closeTreeAfterFn {
		defer tree.Close()
	}
	return fn(tree)
}

func (p *Pool) acquireParser(b *langBucket) (CSTParser, error) {
	b.mu.Lock()
	n := len(b.idle)
	if n > 0 {
		parser := b.idle[n-1]
		b.idle[n-1] = nil
		b.idle = b.idle[:n-1]
		b.mu.Unlock()
		return parser, nil
	}
	b.mu.Unlock()

	parser, err := p.backend.NewParser(b.lang)
	if err != nil {
		return nil, fmt.Errorf("treesitter: new parser (%s): %w", b.lang, err)
	}
	return parser, nil
}

func (p *Pool) releaseParser(b *langBucket, parser CSTParser) {
	if parser == nil {
		return
	}
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		parser.Close()
		return
	}

	parser.Reset()

	b.mu.Lock()
	if len(b.idle) >= p.opts.MaxParsersPerLang {
		b.mu.Unlock()
		parser.Close()
		return
	}
	b.idle = append(b.idle, parser)
	b.mu.Unlock()
}

func normalizePoolGrammar(lang string) string {
	switch normalizeLang(lang) {
	case "ts":
		return "ts"
	case "tsx":
		return "tsx"
	case "js":
		return "js"
	case "jsx":
		return "jsx"
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

// IsMinifiedOrGenerated reports whether a JS/TS artifact should be excluded or
// classified as generated/minified noise based on filename conventions, header
// generation markers, or single-line >4 KiB bundle lines.
func IsMinifiedOrGenerated(path string, content []byte) bool {
	return scope.IsMinifiedOrGenerated(path, content)
}
