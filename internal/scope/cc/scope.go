// Package cc re-exports the C/C++ BuildScope Extractor from
// github.com/0xmhha/knowledge-system/pkg/scope/cc for backward compatibility
// with internal callers.
package cc

import pkgcc "github.com/0xmhha/knowledge-system/pkg/scope/cc"

// Extractor aliases pkgcc.Extractor.
type Extractor = pkgcc.Extractor

// NewExtractor returns a C/C++ ScopeExtractor.
func NewExtractor() *Extractor {
	return pkgcc.NewExtractor()
}
