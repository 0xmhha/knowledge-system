// Package cst defines the shared Concrete Syntax Tree (CST) node, tree,
// parser, and backend abstractions used by both the Pure-Go Tree-sitter
// parser and optional CGO backends (such as adapters/treesitter-cgo).
package cst

import (
	"context"
	"errors"
	"strings"
	"sync"
)

var (
	// ErrPoolClosed is returned when Parse or ParseWith is called after Pool.Close.
	ErrPoolClosed = errors.New("treesitter: parser pool closed")

	// ErrUnsupportedGrammar is returned when a grammar is not registered in the pool.
	ErrUnsupportedGrammar = errors.New("treesitter: unsupported grammar")

	// ErrParseTimedOut is returned when parsing aborts due to timeout or nil tree.
	ErrParseTimedOut = errors.New("treesitter: parse aborted or timed out")
)

// NormalizeGrammar normalizes a language or file-type identifier into a
// canonical CST grammar key ("ts", "tsx", "js", "jsx", etc.).
func NormalizeGrammar(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "ts", "typescript":
		return "ts"
	case "tsx":
		return "tsx"
	case "js", "javascript", "mjs", "cjs":
		return "js"
	case "jsx":
		return "jsx"
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

// Point represents a zero-based (row, column) source location in a CST.
type Point struct {
	Row    uint
	Column uint
}

type nodeField struct {
	name string
	node *Node
}

// Node represents a single syntax node in a Pure-Go Concrete Syntax Tree.
// It exposes a Tree-sitter-compatible read API so both the built-in Pure-Go
// parser and optional external backends (such as adapters/treesitter-cgo) share
// one abstraction.
type Node struct {
	kind       string
	named      bool
	hasError   bool
	startByte  uint
	endByte    uint
	startPos   Point
	endPos     Point
	parent     *Node
	children   []*Node
	namedChild []*Node
	fields     []nodeField
}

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
	return &Node{
		kind:      kind,
		named:     named,
		hasError:  hasError,
		startByte: startByte,
		endByte:   endByte,
		startPos:  startPos,
		endPos:    endPos,
	}
}

// AddChild attaches child to n and optionally binds it under fieldName.
// If child has errors, n.hasError is marked true as well.
func (n *Node) AddChild(child *Node, fieldName string) {
	if n == nil || child == nil {
		return
	}
	child.parent = n
	n.children = append(n.children, child)
	if child.named {
		n.namedChild = append(n.namedChild, child)
	}
	if fieldName != "" {
		n.fields = append(n.fields, nodeField{name: fieldName, node: child})
	}
	if child.hasError {
		n.hasError = true
	}
}

// SetKind updates the grammar symbol name on n.
func (n *Node) SetKind(kind string) {
	if n != nil {
		n.kind = kind
	}
}

// SetHasError updates the error flag on n.
func (n *Node) SetHasError(v bool) {
	if n != nil {
		n.hasError = v
	}
}

// SetStartByte updates the start byte offset on n.
func (n *Node) SetStartByte(b uint) {
	if n != nil {
		n.startByte = b
	}
}

// SetEndByte updates the end byte offset on n.
func (n *Node) SetEndByte(b uint) {
	if n != nil {
		n.endByte = b
	}
}

// SetStartPos updates the start position on n.
func (n *Node) SetStartPos(p Point) {
	if n != nil {
		n.startPos = p
	}
}

// SetEndPos updates the end position on n.
func (n *Node) SetEndPos(p Point) {
	if n != nil {
		n.endPos = p
	}
}

// Kind returns the grammar symbol name of the node.
func (n *Node) Kind() string {
	if n == nil {
		return ""
	}
	return n.kind
}

// IsNamed reports whether the node is a named grammar symbol.
func (n *Node) IsNamed() bool {
	return n != nil && n.named
}

// HasError reports whether this node or any of its descendants contains a syntax error.
func (n *Node) HasError() bool {
	return n != nil && n.hasError
}

// StartByte returns the zero-based inclusive start byte offset.
func (n *Node) StartByte() uint {
	if n == nil {
		return 0
	}
	return n.startByte
}

// EndByte returns the zero-based exclusive end byte offset.
func (n *Node) EndByte() uint {
	if n == nil {
		return 0
	}
	return n.endByte
}

// StartPosition returns the zero-based start (Row, Column) position.
func (n *Node) StartPosition() Point {
	if n == nil {
		return Point{}
	}
	return n.startPos
}

// EndPosition returns the zero-based end (Row, Column) position.
func (n *Node) EndPosition() Point {
	if n == nil {
		return Point{}
	}
	return n.endPos
}

// ChildCount returns the total number of direct child nodes (named and unnamed).
func (n *Node) ChildCount() uint {
	if n == nil {
		return 0
	}
	return uint(len(n.children))
}

// Child returns the i-th direct child node, or nil if out of range.
func (n *Node) Child(i uint) *Node {
	if n == nil || i >= uint(len(n.children)) {
		return nil
	}
	return n.children[i]
}

// NamedChildCount returns the number of named direct child nodes.
func (n *Node) NamedChildCount() uint {
	if n == nil {
		return 0
	}
	return uint(len(n.namedChild))
}

// NamedChild returns the i-th named direct child node, or nil if out of range.
func (n *Node) NamedChild(i uint) *Node {
	if n == nil || i >= uint(len(n.namedChild)) {
		return nil
	}
	return n.namedChild[i]
}

// ChildByFieldName returns the first child bound to fieldName, or nil if absent.
func (n *Node) ChildByFieldName(name string) *Node {
	if n == nil || name == "" {
		return nil
	}
	for _, f := range n.fields {
		if f.name == name {
			return f.node
		}
	}
	return nil
}

// Parent returns the parent node, or nil for the root node.
func (n *Node) Parent() *Node {
	if n == nil {
		return nil
	}
	return n.parent
}

// Tree represents a parsed Concrete Syntax Tree.
type Tree struct {
	root      *Node
	closeOnce sync.Once
	closeFn   func()
}

// NewTree constructs a Tree rooted at root with an optional cleanup hook.
func NewTree(root *Node, closeFn func()) *Tree {
	return &Tree{
		root:    root,
		closeFn: closeFn,
	}
}

// RootNode returns the root CST node.
func (t *Tree) RootNode() *Node {
	if t == nil {
		return nil
	}
	return t.root
}

// Close releases any optional backend resources attached to the tree.
func (t *Tree) Close() {
	if t == nil {
		return
	}
	t.closeOnce.Do(func() {
		if t.closeFn != nil {
			t.closeFn()
		}
	})
}

// CSTParser parses source bytes for a single configured language into a *Tree.
type CSTParser interface {
	Parse(ctx context.Context, src []byte) (*Tree, error)
	Reset()
	Close()
}

// CSTBackend supplies language-specific CSTParser instances for Pool.
type CSTBackend interface {
	Supports(lang string) bool
	NewParser(lang string) (CSTParser, error)
}
