// Package identity re-exports Canonical SymbolID Grammar v2 and surrogate
// key helpers from github.com/0xmhha/knowledge-system/pkg/identity for backward
// compatibility with internal callers.
package identity

import pkgidentity "github.com/0xmhha/knowledge-system/pkg/identity"

// Supported language prefixes in Canonical SymbolID Grammar v2.
const (
	LangGo     = pkgidentity.LangGo
	LangPython = pkgidentity.LangPython
	LangTS     = pkgidentity.LangTS
	LangJS     = pkgidentity.LangJS
	LangRust   = pkgidentity.LangRust
	LangC      = pkgidentity.LangC
	LangCPP    = pkgidentity.LangCPP
	LangJava   = pkgidentity.LangJava
	LangSol    = pkgidentity.LangSol
	LangProto  = pkgidentity.LangProto
)

var (
	ErrInvalidSymbolID = pkgidentity.ErrInvalidSymbolID
	ErrUnsupportedLang = pkgidentity.ErrUnsupportedLang
)

// Parts aliases pkgidentity.Parts.
type Parts = pkgidentity.Parts

// IsSupportedLang reports whether lang is one of the canonical grammar v2 languages.
func IsSupportedLang(lang string) bool {
	return pkgidentity.IsSupportedLang(lang)
}

// Format encodes Parts into a canonical SymbolID v2 string.
func Format(p Parts) string {
	return pkgidentity.Format(p)
}

// Parse decodes a canonical SymbolID v2 string into its Parts.
func Parse(id string) (Parts, error) {
	return pkgidentity.Parse(id)
}

// SimpleName extracts the terminal member name from a symbol_path.
func SimpleName(symbolPath string) string {
	return pkgidentity.SimpleName(symbolPath)
}

// SymPK returns a deterministic non-zero signed 63-bit integer surrogate key for symbolID.
func SymPK(symbolID string) int64 {
	return pkgidentity.SymPK(symbolID)
}

// SymPKForGen returns a deterministic non-zero signed 63-bit integer surrogate key scoped to (viewGen, symbolID).
func SymPKForGen(viewGen int64, symbolID string) int64 {
	return pkgidentity.SymPKForGen(viewGen, symbolID)
}

// FileID returns a deterministic non-zero signed 63-bit integer surrogate key for (viewGen, filePath).
func FileID(viewGen int64, filePath string) int64 {
	return pkgidentity.FileID(viewGen, filePath)
}
