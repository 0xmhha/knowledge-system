// Package scipbridge re-exports the pure-Go SCIP Protobuf wire decoder/encoder
// and SPI SemanticUnit importer from
// github.com/0xmhha/knowledge-system/pkg/frontend/scipbridge for backward
// compatibility with internal callers.
package scipbridge

import (
	pkgscip "github.com/0xmhha/knowledge-system/pkg/frontend/scipbridge"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// SCIP SymbolRole bitmask constants (from scip.proto).
const (
	RoleUnspecified = pkgscip.RoleUnspecified
	RoleDefinition  = pkgscip.RoleDefinition
	RoleImport      = pkgscip.RoleImport
	RoleWriteAccess = pkgscip.RoleWriteAccess
	RoleReadAccess  = pkgscip.RoleReadAccess
	RoleGenerated   = pkgscip.RoleGenerated
	RoleTest        = pkgscip.RoleTest
)

// SCIP SymbolInformation.Kind constants (subset matching scip.proto).
const (
	SymbolKindUnspecified = pkgscip.SymbolKindUnspecified
	SymbolKindClass       = pkgscip.SymbolKindClass
	SymbolKindConstant    = pkgscip.SymbolKindConstant
	SymbolKindConstructor = pkgscip.SymbolKindConstructor
	SymbolKindEnum        = pkgscip.SymbolKindEnum
	SymbolKindEnumMember  = pkgscip.SymbolKindEnumMember
	SymbolKindField       = pkgscip.SymbolKindField
	SymbolKindFunction    = pkgscip.SymbolKindFunction
	SymbolKindInterface   = pkgscip.SymbolKindInterface
	SymbolKindMacro       = pkgscip.SymbolKindMacro
	SymbolKindMethod      = pkgscip.SymbolKindMethod
	SymbolKindModule      = pkgscip.SymbolKindModule
	SymbolKindNamespace   = pkgscip.SymbolKindNamespace
	SymbolKindPackage     = pkgscip.SymbolKindPackage
	SymbolKindProperty    = pkgscip.SymbolKindProperty
	SymbolKindStruct      = pkgscip.SymbolKindStruct
	SymbolKindTrait       = pkgscip.SymbolKindTrait
	SymbolKindType        = pkgscip.SymbolKindType
	SymbolKindTypeAlias   = pkgscip.SymbolKindTypeAlias
	SymbolKindVariable    = pkgscip.SymbolKindVariable
)

// Type aliases for pkg/frontend/scipbridge structures.
type (
	Index             = pkgscip.Index
	Metadata          = pkgscip.Metadata
	ToolInfo          = pkgscip.ToolInfo
	Document          = pkgscip.Document
	Occurrence        = pkgscip.Occurrence
	SymbolInformation = pkgscip.SymbolInformation
	Relationship      = pkgscip.Relationship
)

// EncodeIndex serializes idx into canonical SCIP Protobuf binary wire format.
func EncodeIndex(idx Index) []byte {
	return pkgscip.EncodeIndex(idx)
}

// DecodeIndex decodes a SCIP Protobuf binary payload into Index.
func DecodeIndex(data []byte) (Index, error) {
	return pkgscip.DecodeIndex(data)
}

// ImportSCIPFile reads a SCIP binary index file from disk and imports it into a
// TierCompilerVerified spi.SemanticUnit scoped to scope.
func ImportSCIPFile(path string, scope spi.BuildScope) (spi.SemanticUnit, error) {
	return pkgscip.ImportSCIPFile(path, scope)
}

// ImportSCIP decodes a SCIP binary protobuf payload and maps its documents,
// symbol definitions, enclosing-scope references/calls/field-accesses, and
// relationships into a canonical spi.SemanticUnit at TierCompilerVerified.
func ImportSCIP(data []byte, scope spi.BuildScope) (spi.SemanticUnit, error) {
	return pkgscip.ImportSCIP(data, scope)
}

// MapSCIPSymbol translates an official SCIP symbol string into a Canonical
// SymbolID Grammar v2 string and its parsed identity.Parts.
func MapSCIPSymbol(scipSym, docLang, docRelPath string) (string, identity.Parts) {
	return pkgscip.MapSCIPSymbol(scipSym, docLang, docRelPath)
}
