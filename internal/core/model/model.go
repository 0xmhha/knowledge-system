// Package model re-exports the canonical Universal Symbol Contract v2 types
// from github.com/0xmhha/knowledge-system/pkg/model for backward compatibility
// with internal callers.
package model

import pkgmodel "github.com/0xmhha/knowledge-system/pkg/model"

// ProvenanceTier ranks the evidentiary strength of a symbol, edge, or finding.
type ProvenanceTier = pkgmodel.ProvenanceTier

const (
	TierTypeHierarchy    = pkgmodel.TierTypeHierarchy
	TierASTStructural    = pkgmodel.TierASTStructural
	TierRuntimeObserved  = pkgmodel.TierRuntimeObserved
	TierStaticFlow       = pkgmodel.TierStaticFlow
	TierCompilerVerified = pkgmodel.TierCompilerVerified
)

// Layer partitions code artifacts so production retrieval excludes test,
// generated, and external noise unless explicitly requested.
type Layer = pkgmodel.Layer

const (
	LayerProduction = pkgmodel.LayerProduction
	LayerTest       = pkgmodel.LayerTest
	LayerGenerated  = pkgmodel.LayerGenerated
	LayerOutside    = pkgmodel.LayerOutside
)

// LayerFromInt decodes a file_trigrams.layer integer back into a Layer.
func LayerFromInt(v int) Layer {
	return pkgmodel.LayerFromInt(v)
}

// EdgeKindID is the compact integer identifier stored in edges.kind_id.
type EdgeKindID = pkgmodel.EdgeKindID

const (
	EdgeCalls             = pkgmodel.EdgeCalls
	EdgeInvokes           = pkgmodel.EdgeInvokes
	EdgeDispatchesTo      = pkgmodel.EdgeDispatchesTo
	EdgeReadsField        = pkgmodel.EdgeReadsField
	EdgeWritesField       = pkgmodel.EdgeWritesField
	EdgeReferences        = pkgmodel.EdgeReferences
	EdgeImplements        = pkgmodel.EdgeImplements
	EdgeExtends           = pkgmodel.EdgeExtends
	EdgeOverrides         = pkgmodel.EdgeOverrides
	EdgeUsesType          = pkgmodel.EdgeUsesType
	EdgeInstantiates      = pkgmodel.EdgeInstantiates
	EdgeSpawns            = pkgmodel.EdgeSpawns
	EdgeAcquiresLock      = pkgmodel.EdgeAcquiresLock
	EdgeReleasesLock      = pkgmodel.EdgeReleasesLock
	EdgeAccessedUnderLock = pkgmodel.EdgeAccessedUnderLock
	EdgeSendsTo           = pkgmodel.EdgeSendsTo
	EdgeRecvsFrom         = pkgmodel.EdgeRecvsFrom
	EdgeCloses            = pkgmodel.EdgeCloses
	EdgeTriggers          = pkgmodel.EdgeTriggers
	EdgeFlowsTo           = pkgmodel.EdgeFlowsTo
	EdgePropagatesError   = pkgmodel.EdgePropagatesError
	EdgeRegisters         = pkgmodel.EdgeRegisters
	EdgeLinksTo           = pkgmodel.EdgeLinksTo
	EdgeBindsTo           = pkgmodel.EdgeBindsTo
	EdgeServes            = pkgmodel.EdgeServes
	EdgeRequests          = pkgmodel.EdgeRequests
	EdgeGovernedBy        = pkgmodel.EdgeGovernedBy
	EdgeTests             = pkgmodel.EdgeTests
	EdgeImports           = pkgmodel.EdgeImports
	EdgeDefines           = pkgmodel.EdgeDefines

	EdgeContains           = pkgmodel.EdgeContains
	EdgeExports            = pkgmodel.EdgeExports
	EdgeTimeoutPath        = pkgmodel.EdgeTimeoutPath
	EdgeCancellationPath   = pkgmodel.EdgeCancellationPath
	EdgeHasSecurityPattern = pkgmodel.EdgeHasSecurityPattern
	EdgeHandles            = pkgmodel.EdgeHandles
	EdgeOperatesOn         = pkgmodel.EdgeOperatesOn
	EdgeRunsFunc           = pkgmodel.EdgeRunsFunc
	EdgeRunsUnderLock      = pkgmodel.EdgeRunsUnderLock
	EdgeListensOn          = pkgmodel.EdgeListensOn
	EdgeHandlesMessage     = pkgmodel.EdgeHandlesMessage
	EdgeRPCCalls           = pkgmodel.EdgeRPCCalls
	EdgeHTTPCalls          = pkgmodel.EdgeHTTPCalls
	EdgeGRPCListensOn      = pkgmodel.EdgeGRPCListensOn
	EdgeGRPCCalls          = pkgmodel.EdgeGRPCCalls
	EdgeAwaits             = pkgmodel.EdgeAwaits
	EdgeUsingFor           = pkgmodel.EdgeUsingFor
	EdgeHasModifier        = pkgmodel.EdgeHasModifier
	EdgeEmitsEvent         = pkgmodel.EdgeEmitsEvent
	EdgeReadsMapping       = pkgmodel.EdgeReadsMapping
	EdgeWritesMapping      = pkgmodel.EdgeWritesMapping
	EdgeHasDecorator       = pkgmodel.EdgeHasDecorator
	EdgeRevertsWith        = pkgmodel.EdgeRevertsWith
	EdgeLiteralPassedTo    = pkgmodel.EdgeLiteralPassedTo
)

// EdgeKindName returns the canonical string name for id, or "" if unknown.
func EdgeKindName(id EdgeKindID) string {
	return pkgmodel.EdgeKindName(id)
}

// ParseEdgeKindID resolves a canonical edge kind name to its EdgeKindID.
func ParseEdgeKindID(name string) (EdgeKindID, bool) {
	return pkgmodel.ParseEdgeKindID(name)
}

// AllEdgeKindIDs returns every registered EdgeKindID in ascending numeric order.
func AllEdgeKindIDs() []EdgeKindID {
	return pkgmodel.AllEdgeKindIDs()
}

// FactKindID enumerates the compact statement/execution-order fact kinds.
type FactKindID = pkgmodel.FactKindID

const (
	FactCallSite     = pkgmodel.FactCallSite
	FactIf           = pkgmodel.FactIf
	FactLoop         = pkgmodel.FactLoop
	FactSwitchSelect = pkgmodel.FactSwitchSelect
	FactDefer        = pkgmodel.FactDefer
	FactGoSpawn      = pkgmodel.FactGoSpawn
	FactChanSend     = pkgmodel.FactChanSend
	FactChanRecv     = pkgmodel.FactChanRecv
	FactLockAcq      = pkgmodel.FactLockAcq
	FactLockRel      = pkgmodel.FactLockRel
	FactFieldWrite   = pkgmodel.FactFieldWrite
	FactJumpReturn   = pkgmodel.FactJumpReturn
	FactClosureArg   = pkgmodel.FactClosureArg
)

// StmtFact flag bitmask constants for StmtFact.Flags.
const (
	FactFlagInLoop      = pkgmodel.FactFlagInLoop
	FactFlagUnderLock   = pkgmodel.FactFlagUnderLock
	FactFlagNegatedCond = pkgmodel.FactFlagNegatedCond
	FactFlagErrorBranch = pkgmodel.FactFlagErrorBranch
	FactFlagAliasApprox = pkgmodel.FactFlagAliasApprox
)

// FactKindName returns the canonical name for id, or "" if unknown.
func FactKindName(id FactKindID) string {
	return pkgmodel.FactKindName(id)
}

// ParseFactKindID resolves a canonical fact kind name to its FactKindID.
func ParseFactKindID(name string) (FactKindID, bool) {
	return pkgmodel.ParseFactKindID(name)
}

// Type aliases for Universal Symbol Contract v2 structs.
type (
	BuildConfig        = pkgmodel.BuildConfig
	ViewGeneration     = pkgmodel.ViewGeneration
	FileBlob           = pkgmodel.FileBlob
	FileDep            = pkgmodel.FileDep
	Symbol             = pkgmodel.Symbol
	Edge               = pkgmodel.Edge
	StmtFact           = pkgmodel.StmtFact
	UnresolvedRef      = pkgmodel.UnresolvedRef
	ReachEntry         = pkgmodel.ReachEntry
	ChangeRequest      = pkgmodel.ChangeRequest
	SymbolChange       = pkgmodel.SymbolChange
	VectorChunk        = pkgmodel.VectorChunk
	ChunkSymbolLink    = pkgmodel.ChunkSymbolLink
	PendingDecision    = pkgmodel.PendingDecision
	DecisionAuditEntry = pkgmodel.DecisionAuditEntry
	SafetyFinding      = pkgmodel.SafetyFinding
)
