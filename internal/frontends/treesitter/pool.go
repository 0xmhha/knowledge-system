package treesitter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	sitter "github.com/tree-sitter/go-tree-sitter"
	jsbind "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	tsbind "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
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
	MinifiedLineBytes = 4096
)

var (
	// ErrPoolClosed is returned when Parse or ParseWith is called after Pool.Close.
	ErrPoolClosed = errors.New("treesitter: parser pool closed")

	// ErrUnsupportedGrammar is returned when a grammar is not registered in the pool.
	ErrUnsupportedGrammar = errors.New("treesitter: unsupported grammar")

	// ErrParseTimedOut is returned when parsing aborts due to timeout or nil tree.
	ErrParseTimedOut = errors.New("treesitter: parse aborted or timed out")
)

// PoolOptions configures a crash-isolated Tree-sitter Parser Pool.
type PoolOptions struct {
	MaxParsersPerLang int
	HeavyGateLimit    int
	LargeFileBytes    int
	DefaultTimeout    time.Duration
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
	sem  chan struct{}
	mu   sync.Mutex
	idle []*sitter.Parser
	lang *sitter.Language
}

// Pool manages bounded, reusable go-tree-sitter *Parser instances per grammar
// with heavy-file concurrency gating, per-parse timeout cancellation, and panic
// recovery (crash isolation).
type Pool struct {
	opts      PoolOptions
	heavyGate chan struct{}
	buckets   map[string]*langBucket

	mu     sync.RWMutex
	closed bool

	// testHook is an optional callback invoked under panic recovery inside
	// parseWithHook for deterministic crash-isolation unit testing.
	testHook func(lang string, src []byte)
}

// NewPool creates a new Tree-sitter Pool with the supplied options (or defaults
// for zero-valued fields).
func NewPool(opts PoolOptions) *Pool {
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

	grammars := map[string]*sitter.Language{
		"ts":  sitter.NewLanguage(unsafe.Pointer(tsbind.LanguageTypescript())),
		"tsx": sitter.NewLanguage(unsafe.Pointer(tsbind.LanguageTSX())),
		"js":  sitter.NewLanguage(unsafe.Pointer(jsbind.Language())),
		"jsx": sitter.NewLanguage(unsafe.Pointer(jsbind.Language())),
	}

	buckets := make(map[string]*langBucket, len(grammars))
	for name, langPtr := range grammars {
		buckets[name] = &langBucket{
			sem:  make(chan struct{}, opts.MaxParsersPerLang),
			lang: langPtr,
		}
	}

	return &Pool{
		opts:      opts,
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
func (p *Pool) Parse(ctx context.Context, lang string, src []byte) (*sitter.Tree, error) {
	var out *sitter.Tree
	err := p.parseInternal(ctx, lang, src, false, func(t *sitter.Tree) error {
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
func (p *Pool) ParseWith(ctx context.Context, lang string, src []byte, fn func(*sitter.Tree) error) error {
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
	fn func(*sitter.Tree) error,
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

	if timeout > 0 {
		micros := uint64(timeout.Microseconds())
		if micros == 0 {
			micros = 1
		}
		parser.SetTimeoutMicros(micros) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	} else {
		parser.SetTimeoutMicros(0) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	}

	defer func() {
		if r := recover(); r != nil {
			panicked = true
			retErr = fmt.Errorf("treesitter: recovered panic (%s): %v", norm, r)
		}
	}()

	if hook != nil {
		hook(norm, src)
	}

	var cancelFlag uintptr
	parser.SetCancellationFlag(&cancelFlag) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	finish := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-parseCtx.Done():
			atomic.StoreUintptr(&cancelFlag, 1)
		case <-finish:
		}
	}()
	tree := parser.Parse(src, nil)
	close(finish)
	<-watcherDone
	parser.SetCancellationFlag(nil) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26

	if tree == nil {
		if err := parseCtx.Err(); err != nil {
			return fmt.Errorf("%w: %v", ErrParseTimedOut, err)
		}
		return ErrParseTimedOut
	}
	if err := parseCtx.Err(); err != nil {
		tree.Close()
		return fmt.Errorf("%w: %v", ErrParseTimedOut, err)
	}

	if closeTreeAfterFn {
		defer tree.Close()
	}
	return fn(tree)
}

func (p *Pool) acquireParser(b *langBucket) (*sitter.Parser, error) {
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

	parser := sitter.NewParser()
	if err := parser.SetLanguage(b.lang); err != nil {
		parser.Close()
		return nil, fmt.Errorf("treesitter: set language: %w", err)
	}
	return parser, nil
}

func (p *Pool) releaseParser(b *langBucket, parser *sitter.Parser) {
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
	parser.SetTimeoutMicros(0) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26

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
	lower := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(lower)

	for _, suffix := range []string{
		".min.js", ".min.mjs", ".min.cjs",
		".bundle.js", ".bundle.mjs", ".bundle.cjs",
		".chunk.js",
		".d.ts", ".d.mts", ".d.cts",
		".gen.ts", ".gen.js",
		".generated.ts", ".generated.js",
		".pb.ts", ".pb.js",
	} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}

	if len(content) == 0 {
		return false
	}

	// Inspect header (first 2 KiB) for explicit code-generation markers.
	headerLen := len(content)
	if headerLen > 2048 {
		headerLen = 2048
	}
	header := string(content[:headerLen])
	headerLower := strings.ToLower(header)
	if strings.Contains(headerLower, "@generated") ||
		strings.Contains(headerLower, "code generated") && strings.Contains(headerLower, "do not edit") ||
		strings.Contains(headerLower, "auto-generated") ||
		strings.Contains(headerLower, "autogenerated") ||
		strings.Contains(headerLower, "generated by ") ||
		strings.Contains(headerLower, "do not edit this file") ||
		strings.Contains(headerLower, "sourcemappingurl=data:") {
		return true
	}

	// Detect minified bundles where any single line exceeds 4 KiB.
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			if i-start > MinifiedLineBytes {
				return true
			}
			start = i + 1
		}
	}
	if len(content)-start > MinifiedLineBytes {
		return true
	}

	// Also detect inline data sourcemaps near EOF.
	if len(content) > 2048 {
		tail := bytes.ToLower(content[len(content)-2048:])
		if bytes.Contains(tail, []byte("sourcemappingurl=data:")) {
			return true
		}
	}

	return false
}
