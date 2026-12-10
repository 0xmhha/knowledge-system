// Package rust re-exports the Rust Cargo BuildScope Extractor from
// github.com/0xmhha/knowledge-system/pkg/scope/rust for backward compatibility
// with internal callers.
package rust

import pkgrs "github.com/0xmhha/knowledge-system/pkg/scope/rust"

// Type aliases re-exported from pkg/scope/rust.
type (
	CrateInfo     = pkgrs.CrateInfo
	CargoManifest = pkgrs.CargoManifest
	Extractor     = pkgrs.Extractor
)

// NewExtractor returns a Rust ScopeExtractor.
func NewExtractor() *Extractor {
	return pkgrs.NewExtractor()
}

// CrateModulePath computes the canonical Rust module path for a source file.
func CrateModulePath(relSlash, crateRelDir, crateName string) string {
	return pkgrs.CrateModulePath(relSlash, crateRelDir, crateName)
}

// NormalizeCrateIdent normalizes Cargo crate names into valid Rust identifiers.
func NormalizeCrateIdent(name string) string {
	return pkgrs.NormalizeCrateIdent(name)
}

// ParseCargoToml parses a Cargo.toml manifest file.
func ParseCargoToml(path string) (CargoManifest, error) {
	return pkgrs.ParseCargoToml(path)
}
