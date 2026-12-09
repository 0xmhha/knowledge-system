// Package golang re-exports the Go BuildScope Extractor (Layer 0) from
// github.com/0xmhha/knowledge-system/pkg/scope/golang for backward
// compatibility with internal callers.
package golang

import pkggolang "github.com/0xmhha/knowledge-system/pkg/scope/golang"

// Extractor aliases pkggolang.Extractor.
type Extractor = pkggolang.Extractor

// NewExtractor returns a Go ScopeExtractor.
func NewExtractor() *Extractor {
	return pkggolang.NewExtractor()
}
