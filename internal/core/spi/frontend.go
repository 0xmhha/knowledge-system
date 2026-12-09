// Package spi re-exports the Hexagonal Core Service Provider Interfaces (SPI)
// from github.com/0xmhha/knowledge-system/pkg/spi for backward compatibility
// with internal callers.
package spi

import pkgspi "github.com/0xmhha/knowledge-system/pkg/spi"

// ProvenanceTier aliases pkgspi.ProvenanceTier.
type ProvenanceTier = pkgspi.ProvenanceTier

const (
	TierTypeHierarchy    = pkgspi.TierTypeHierarchy
	TierASTStructural    = pkgspi.TierASTStructural
	TierRuntimeObserved  = pkgspi.TierRuntimeObserved
	TierStaticFlow       = pkgspi.TierStaticFlow
	TierCompilerVerified = pkgspi.TierCompilerVerified
)

// Type aliases for core SPI structures and interfaces.
type (
	CFG          = pkgspi.CFG
	DefUseResult = pkgspi.DefUseResult
	StmtFact     = pkgspi.StmtFact

	BuildScope        = pkgspi.BuildScope
	ScopedFile        = pkgspi.ScopedFile
	ExternalModule    = pkgspi.ExternalModule
	ExplicitInclude   = pkgspi.ExplicitInclude
	ScopeOptions      = pkgspi.ScopeOptions
	EdgeSpec          = pkgspi.EdgeSpec
	StmtFactSpec      = pkgspi.StmtFactSpec
	UnresolvedRefSpec = pkgspi.UnresolvedRefSpec
	FastUnit          = pkgspi.FastUnit
	SemanticUnit      = pkgspi.SemanticUnit
	SymbolRef         = pkgspi.SymbolRef
	DiagnosticFinding = pkgspi.DiagnosticFinding
	TruthFact         = pkgspi.TruthFact

	ScopeExtractor   = pkgspi.ScopeExtractor
	LanguageFrontend = pkgspi.LanguageFrontend
	OnDemandAnalyzer = pkgspi.OnDemandAnalyzer
	LanguageVerifier = pkgspi.LanguageVerifier
	CrossLangLinker  = pkgspi.CrossLangLinker
	Registry         = pkgspi.Registry
)

// Canonical TruthFact kinds.
const (
	TruthFactDecl          = pkgspi.TruthFactDecl
	TruthFactStaticCall    = pkgspi.TruthFactStaticCall
	TruthFactInterfaceCall = pkgspi.TruthFactInterfaceCall
	TruthFactOutsideCall   = pkgspi.TruthFactOutsideCall
)

// NewRegistry returns an initialized empty SPI Registry.
func NewRegistry() *Registry {
	return pkgspi.NewRegistry()
}
