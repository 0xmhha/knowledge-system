// Package python re-exports the Python BuildScope Extractor from
// github.com/0xmhha/knowledge-system/pkg/scope/python for backward
// compatibility with internal callers.
package python

import pkgpy "github.com/0xmhha/knowledge-system/pkg/scope/python"

// Extractor aliases pkgpy.Extractor.
type Extractor = pkgpy.Extractor

// NewExtractor returns a Python ScopeExtractor.
func NewExtractor() *Extractor {
	return pkgpy.NewExtractor()
}

// DottedModuleName computes the canonical dotted Python module name from a
// slash-normalized relative path.
func DottedModuleName(relSlash string, stripLeadingSrc bool) string {
	return pkgpy.DottedModuleName(relSlash, stripLeadingSrc)
}
