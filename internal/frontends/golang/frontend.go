// Package golang re-exports the native Go LanguageFrontend (Tier A AST +
// Tier B go/packages + go/types + SSA/VTA + rules.Analyzer) and independent
// Go LanguageVerifier from github.com/0xmhha/knowledge-system/pkg/frontend/golang
// for backward compatibility with internal callers.
package golang

import pkggolang "github.com/0xmhha/knowledge-system/pkg/frontend/golang"

// Type aliases re-exported from pkg/frontend/golang.
type (
	Frontend = pkggolang.Frontend
	Verifier = pkggolang.Verifier
)

// NewFrontend returns a Go LanguageFrontend.
func NewFrontend() *Frontend {
	return pkggolang.NewFrontend()
}

// NewVerifier returns a Go LanguageVerifier.
func NewVerifier() *Verifier {
	return pkggolang.NewVerifier()
}

// WithPkgAttr merges the Go package name attribute into attrsJSON when pkgName
// is non-empty.
func WithPkgAttr(attrsJSON, pkgName string) string {
	return pkggolang.WithPkgAttr(attrsJSON, pkgName)
}

func withPkgAttr(attrsJSON, pkgName string) string {
	return pkggolang.WithPkgAttr(attrsJSON, pkgName)
}
