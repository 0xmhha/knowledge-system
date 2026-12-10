// Package typescript re-exports the TypeScript/JavaScript BuildScope Extractor
// from github.com/0xmhha/knowledge-system/pkg/scope/typescript for backward
// compatibility with internal callers.
package typescript

import pkgts "github.com/0xmhha/knowledge-system/pkg/scope/typescript"

// Type aliases re-exported from pkg/scope/typescript.
type (
	TSConfig  = pkgts.TSConfig
	Extractor = pkgts.Extractor
)

// NewExtractor returns a TypeScript/JavaScript ScopeExtractor.
func NewExtractor() *Extractor {
	return pkgts.NewExtractor()
}

// ParseTSConfig parses tsconfig.json / jsconfig.json under root.
func ParseTSConfig(root string) (TSConfig, error) {
	return pkgts.ParseTSConfig(root)
}
