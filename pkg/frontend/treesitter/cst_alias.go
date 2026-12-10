package treesitter

import (
	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter/cst"
	"github.com/0xmhha/knowledge-system/pkg/frontend/treesitter/tsparser"
)

// Type aliases re-exported from pkg/frontend/treesitter/cst so callers and
// external CGO adapters only need to import pkg/frontend/treesitter.
type (
	Point      = cst.Point
	Node       = cst.Node
	Tree       = cst.Tree
	CSTParser  = cst.CSTParser
	CSTBackend = cst.CSTBackend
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
	return cst.NewNode(kind, named, hasError, startByte, endByte, startPos, endPos)
}

// NewTree constructs a Tree rooted at root with an optional cleanup hook.
func NewTree(root *Node, closeFn func()) *Tree {
	return cst.NewTree(root, closeFn)
}

// NewPureGoTSBackend returns the built-in Pure-Go CSTBackend supporting
// TypeScript ("ts"), TSX ("tsx"), JavaScript ("js"), and JSX ("jsx").
func NewPureGoTSBackend() CSTBackend {
	return tsparser.NewPureGoTSBackend()
}
