module github.com/0xmhha/knowledge-system/adapters/treesitter-cgo

go 1.25.13

require (
	github.com/0xmhha/knowledge-system v0.0.0
	github.com/tree-sitter/go-tree-sitter v0.25.0
	github.com/tree-sitter/tree-sitter-javascript v0.25.0
	github.com/tree-sitter/tree-sitter-typescript v0.23.2
)

require github.com/mattn/go-pointer v0.0.1 // indirect

replace github.com/0xmhha/knowledge-system => ../..
