// Package treesitter re-exports the Pure-Go Tree-sitter CST pool, Pure-Go
// TS/JS backend, and salience-guided AST body elision utilities from
// github.com/0xmhha/knowledge-system/pkg/frontend/treesitter for backward
// compatibility with internal callers.
package treesitter

import pkgtreesitter "github.com/0xmhha/knowledge-system/pkg/frontend/treesitter"

// Pool and elision constants re-exported from pkg/frontend/treesitter.
const (
	DefaultLargeFileBytes    = pkgtreesitter.DefaultLargeFileBytes
	DefaultMaxParsersPerLang = pkgtreesitter.DefaultMaxParsersPerLang
	DefaultHeavyGateLimit    = pkgtreesitter.DefaultHeavyGateLimit
	DefaultParseTimeout      = pkgtreesitter.DefaultParseTimeout
	MinifiedLineBytes        = pkgtreesitter.MinifiedLineBytes
)

// Sentinel errors re-exported from pkg/frontend/treesitter.
var (
	ErrPoolClosed         = pkgtreesitter.ErrPoolClosed
	ErrUnsupportedGrammar = pkgtreesitter.ErrUnsupportedGrammar
	ErrParseTimedOut      = pkgtreesitter.ErrParseTimedOut
)

// Type aliases re-exported from pkg/frontend/treesitter.
type (
	Point        = pkgtreesitter.Point
	Node         = pkgtreesitter.Node
	Tree         = pkgtreesitter.Tree
	CSTParser    = pkgtreesitter.CSTParser
	CSTBackend   = pkgtreesitter.CSTBackend
	ElideOptions = pkgtreesitter.ElideOptions
	ElideResult  = pkgtreesitter.ElideResult
	PoolOptions  = pkgtreesitter.PoolOptions
	PoolOption   = pkgtreesitter.PoolOption
	Pool         = pkgtreesitter.Pool
)

// NewNode constructs a detached CST node.
func NewNode(
	kind string,
	named bool,
	hasError bool,
	startByte uint,
	endByte uint,
	startPos Point,
	endPos Point,
) *Node {
	return pkgtreesitter.NewNode(kind, named, hasError, startByte, endByte, startPos, endPos)
}

// NewTree constructs a Tree rooted at root with an optional cleanup hook.
func NewTree(root *Node, closeFn func()) *Tree {
	return pkgtreesitter.NewTree(root, closeFn)
}

// DefaultElideOptions returns sensible defaults for neighbor body elision.
func DefaultElideOptions() ElideOptions {
	return pkgtreesitter.DefaultElideOptions()
}

// AnchorLines formats every line of src verbatim with its 1-based `<line>| ` prefix.
func AnchorLines(src string, startLine int) string {
	return pkgtreesitter.AnchorLines(src, startLine)
}

// ElideBody performs salience-guided AST/structural body elision on src.
func ElideBody(lang string, src string, startLine int, opts ElideOptions) ElideResult {
	return pkgtreesitter.ElideBody(lang, src, startLine, opts)
}

// WithCSTBackend injects an external CSTBackend into PoolOptions.
func WithCSTBackend(backend CSTBackend) PoolOption {
	return pkgtreesitter.WithCSTBackend(backend)
}

// DefaultPoolOptions returns production defaults for Pool.
func DefaultPoolOptions() PoolOptions {
	return pkgtreesitter.DefaultPoolOptions()
}

// NewPool creates a new CST Pool with the supplied options.
func NewPool(opts PoolOptions, extra ...PoolOption) *Pool {
	return pkgtreesitter.NewPool(opts, extra...)
}

// IsMinifiedOrGenerated reports whether a JS/TS artifact should be excluded as generated/minified noise.
func IsMinifiedOrGenerated(path string, content []byte) bool {
	return pkgtreesitter.IsMinifiedOrGenerated(path, content)
}

// NewPureGoTSBackend returns the built-in Pure-Go CSTBackend.
func NewPureGoTSBackend() CSTBackend {
	return pkgtreesitter.NewPureGoTSBackend()
}
