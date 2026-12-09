// Package model defines the zero-dependency Universal Symbol Contract v2
// shared across the core graph engine, language frontends, static analyzers,
// and storage adapters.
package model

import "fmt"

// ProvenanceTier ranks the evidentiary strength of a symbol, edge, or finding.
// Higher tiers take precedence during ranking and safety verification.
type ProvenanceTier uint8

const (
	TierTypeHierarchy    ProvenanceTier = 1 // CHA / heuristic / name-based fallback
	TierASTStructural    ProvenanceTier = 2 // Tree-sitter CST structural resolution
	TierRuntimeObserved  ProvenanceTier = 3 // ckg observe / test execution trace
	TierStaticFlow       ProvenanceTier = 4 // SSA/VTA, intra/inter-procedural dataflow
	TierCompilerVerified ProvenanceTier = 5 // go/types, rustc, clangd, tsc, jdtls, SCIP
)

// String returns the canonical lowercase name of the provenance tier.
func (p ProvenanceTier) String() string {
	switch p {
	case TierTypeHierarchy:
		return "type_hierarchy"
	case TierASTStructural:
		return "ast_structural"
	case TierRuntimeObserved:
		return "runtime_observed"
	case TierStaticFlow:
		return "static_flow"
	case TierCompilerVerified:
		return "compiler_verified"
	default:
		return fmt.Sprintf("unknown(%d)", p)
	}
}

// Layer partitions code artifacts so production retrieval excludes test,
// generated, and external noise unless explicitly requested.
type Layer string

const (
	LayerProduction Layer = "production"
	LayerTest       Layer = "test"
	LayerGenerated  Layer = "generated"
	LayerOutside    Layer = "outside"
)

// Valid reports whether l is one of the four canonical layers.
func (l Layer) Valid() bool {
	switch l {
	case LayerProduction, LayerTest, LayerGenerated, LayerOutside:
		return true
	default:
		return false
	}
}

// Int returns the compact integer encoding used by file_trigrams.layer
// (0=production, 1=test, 2=generated, 3=outside; -1 if unknown).
func (l Layer) Int() int {
	switch l {
	case LayerProduction:
		return 0
	case LayerTest:
		return 1
	case LayerGenerated:
		return 2
	case LayerOutside:
		return 3
	default:
		return -1
	}
}

// LayerFromInt decodes a file_trigrams.layer integer back into a Layer.
func LayerFromInt(v int) Layer {
	switch v {
	case 0:
		return LayerProduction
	case 1:
		return LayerTest
	case 2:
		return LayerGenerated
	case 3:
		return LayerOutside
	default:
		return ""
	}
}

// EdgeKindID is the compact integer identifier stored in edges.kind_id.
// IDs 1..30 match the SQLite v2.0 DDL specification; IDs 31+ preserve
// supplementary structural, concurrency, and cross-language relations.
type EdgeKindID uint16

const (
	EdgeCalls             EdgeKindID = 1
	EdgeInvokes           EdgeKindID = 2
	EdgeDispatchesTo      EdgeKindID = 3
	EdgeReadsField        EdgeKindID = 4
	EdgeWritesField       EdgeKindID = 5
	EdgeReferences        EdgeKindID = 6
	EdgeImplements        EdgeKindID = 7
	EdgeExtends           EdgeKindID = 8
	EdgeOverrides         EdgeKindID = 9
	EdgeUsesType          EdgeKindID = 10
	EdgeInstantiates      EdgeKindID = 11
	EdgeSpawns            EdgeKindID = 12
	EdgeAcquiresLock      EdgeKindID = 13
	EdgeReleasesLock      EdgeKindID = 14
	EdgeAccessedUnderLock EdgeKindID = 15
	EdgeSendsTo           EdgeKindID = 16
	EdgeRecvsFrom         EdgeKindID = 17
	EdgeCloses            EdgeKindID = 18
	EdgeTriggers          EdgeKindID = 19
	EdgeFlowsTo           EdgeKindID = 20
	EdgePropagatesError   EdgeKindID = 21
	EdgeRegisters         EdgeKindID = 22
	EdgeLinksTo           EdgeKindID = 23
	EdgeBindsTo           EdgeKindID = 24
	EdgeServes            EdgeKindID = 25
	EdgeRequests          EdgeKindID = 26
	EdgeGovernedBy        EdgeKindID = 27
	EdgeTests             EdgeKindID = 28
	EdgeImports           EdgeKindID = 29
	EdgeDefines           EdgeKindID = 30

	// Extended relation kinds for lossless legacy/multi-language interop.
	EdgeContains           EdgeKindID = 31
	EdgeExports            EdgeKindID = 32
	EdgeTimeoutPath        EdgeKindID = 33
	EdgeCancellationPath   EdgeKindID = 34
	EdgeHasSecurityPattern EdgeKindID = 35
	EdgeHandles            EdgeKindID = 36
	EdgeOperatesOn         EdgeKindID = 37
	EdgeRunsFunc           EdgeKindID = 38
	EdgeRunsUnderLock      EdgeKindID = 39
	EdgeListensOn          EdgeKindID = 40
	EdgeHandlesMessage     EdgeKindID = 41
	EdgeRPCCalls           EdgeKindID = 42
	EdgeHTTPCalls          EdgeKindID = 43
	EdgeGRPCListensOn      EdgeKindID = 44
	EdgeGRPCCalls          EdgeKindID = 45
	EdgeAwaits             EdgeKindID = 46
	EdgeUsingFor           EdgeKindID = 47
	EdgeHasModifier        EdgeKindID = 48
	EdgeEmitsEvent         EdgeKindID = 49
	EdgeReadsMapping       EdgeKindID = 50
	EdgeWritesMapping      EdgeKindID = 51
	EdgeHasDecorator       EdgeKindID = 52
	EdgeRevertsWith        EdgeKindID = 53
	EdgeLiteralPassedTo    EdgeKindID = 54
)

var edgeKindNames = map[EdgeKindID]string{
	EdgeCalls:              "calls",
	EdgeInvokes:            "invokes",
	EdgeDispatchesTo:       "dispatches_to",
	EdgeReadsField:         "reads_field",
	EdgeWritesField:        "writes_field",
	EdgeReferences:         "references",
	EdgeImplements:         "implements",
	EdgeExtends:            "extends",
	EdgeOverrides:          "overrides",
	EdgeUsesType:           "uses_type",
	EdgeInstantiates:       "instantiates",
	EdgeSpawns:             "spawns",
	EdgeAcquiresLock:       "acquires_lock",
	EdgeReleasesLock:       "releases_lock",
	EdgeAccessedUnderLock:  "accessed_under_lock",
	EdgeSendsTo:            "sends_to",
	EdgeRecvsFrom:          "recvs_from",
	EdgeCloses:             "closes",
	EdgeTriggers:           "triggers",
	EdgeFlowsTo:            "flows_to",
	EdgePropagatesError:    "propagates_error",
	EdgeRegisters:          "registers",
	EdgeLinksTo:            "links_to",
	EdgeBindsTo:            "binds_to",
	EdgeServes:             "serves",
	EdgeRequests:           "requests",
	EdgeGovernedBy:         "governed_by",
	EdgeTests:              "tests",
	EdgeImports:            "imports",
	EdgeDefines:            "defines",
	EdgeContains:           "contains",
	EdgeExports:            "exports",
	EdgeTimeoutPath:        "timeout_path",
	EdgeCancellationPath:   "cancellation_path",
	EdgeHasSecurityPattern: "has_security_pattern",
	EdgeHandles:            "handles",
	EdgeOperatesOn:         "operates_on",
	EdgeRunsFunc:           "runs_func",
	EdgeRunsUnderLock:      "runs_under_lock",
	EdgeListensOn:          "listens_on",
	EdgeHandlesMessage:     "handles_message",
	EdgeRPCCalls:           "rpc_calls",
	EdgeHTTPCalls:          "http_calls",
	EdgeGRPCListensOn:      "grpc_listens_on",
	EdgeGRPCCalls:          "grpc_calls",
	EdgeAwaits:             "awaits",
	EdgeUsingFor:           "using_for",
	EdgeHasModifier:        "has_modifier",
	EdgeEmitsEvent:         "emits_event",
	EdgeReadsMapping:       "reads_mapping",
	EdgeWritesMapping:      "writes_mapping",
	EdgeHasDecorator:       "has_decorator",
	EdgeRevertsWith:        "reverts_with",
	EdgeLiteralPassedTo:    "literal_passed_to",
}

var edgeKindByName map[string]EdgeKindID

func init() {
	edgeKindByName = make(map[string]EdgeKindID, len(edgeKindNames))
	for id, name := range edgeKindNames {
		edgeKindByName[name] = id
	}
}

// EdgeKindName returns the canonical string name for id, or "" if unknown.
func EdgeKindName(id EdgeKindID) string {
	return edgeKindNames[id]
}

// ParseEdgeKindID resolves a canonical edge kind name to its EdgeKindID.
func ParseEdgeKindID(name string) (EdgeKindID, bool) {
	id, ok := edgeKindByName[name]
	return id, ok
}

// String implements fmt.Stringer for EdgeKindID.
func (e EdgeKindID) String() string {
	if s := edgeKindNames[e]; s != "" {
		return s
	}
	return fmt.Sprintf("edge_kind(%d)", e)
}

// AllEdgeKindIDs returns every registered EdgeKindID in ascending numeric order.
func AllEdgeKindIDs() []EdgeKindID {
	out := make([]EdgeKindID, 0, len(edgeKindNames))
	for id := EdgeKindID(1); id <= EdgeLiteralPassedTo; id++ {
		if _, ok := edgeKindNames[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// FactKindID enumerates the compact statement/execution-order fact kinds
// stored in stmt_facts (replacing heavyweight statement rows in nodes).
type FactKindID uint8

const (
	FactCallSite     FactKindID = 1
	FactIf           FactKindID = 2
	FactLoop         FactKindID = 3
	FactSwitchSelect FactKindID = 4
	FactDefer        FactKindID = 5
	FactGoSpawn      FactKindID = 6
	FactChanSend     FactKindID = 7
	FactChanRecv     FactKindID = 8
	FactLockAcq      FactKindID = 9
	FactLockRel      FactKindID = 10
	FactFieldWrite   FactKindID = 11
	FactJumpReturn   FactKindID = 12
	FactClosureArg   FactKindID = 13
)

// StmtFact flag bitmask constants for StmtFact.Flags.
const (
	FactFlagInLoop      uint32 = 1 << 0
	FactFlagUnderLock   uint32 = 1 << 1
	FactFlagNegatedCond uint32 = 1 << 2
	FactFlagErrorBranch uint32 = 1 << 3
	FactFlagAliasApprox uint32 = 1 << 4
)

var factKindNames = map[FactKindID]string{
	FactCallSite:     "call_site",
	FactIf:           "if",
	FactLoop:         "loop",
	FactSwitchSelect: "switch_select",
	FactDefer:        "defer",
	FactGoSpawn:      "go_spawn",
	FactChanSend:     "chan_send",
	FactChanRecv:     "chan_recv",
	FactLockAcq:      "lock_acq",
	FactLockRel:      "lock_rel",
	FactFieldWrite:   "field_write",
	FactJumpReturn:   "jump_return",
	FactClosureArg:   "closure_arg",
}

var factKindByName map[string]FactKindID

func init() {
	factKindByName = make(map[string]FactKindID, len(factKindNames))
	for id, name := range factKindNames {
		factKindByName[name] = id
	}
}

// FactKindName returns the canonical name for id, or "" if unknown.
func FactKindName(id FactKindID) string {
	return factKindNames[id]
}

// ParseFactKindID resolves a canonical fact kind name to its FactKindID.
func ParseFactKindID(name string) (FactKindID, bool) {
	id, ok := factKindByName[name]
	return id, ok
}

// String implements fmt.Stringer for FactKindID.
func (f FactKindID) String() string {
	if s := factKindNames[f]; s != "" {
		return s
	}
	return fmt.Sprintf("fact_kind(%d)", f)
}

// BuildConfig describes a build configuration slot mapped to a bit in config_mask.
type BuildConfig struct {
	ConfigBit     int
	ConfigID      string
	BuildSystem   string
	TargetTriple  string
	ToolchainHash string
	ScopeDigest   string
}

// ViewGeneration tracks an immutable or in-progress snapshot generation.
type ViewGeneration struct {
	ViewGen       int64
	ParentGen     *int64
	CommitSHA     string
	State         string // "building" | "active" | "retired"
	IsIncremental bool
	CreatedAt     int64
}

// FileBlob stores deduplicated file-level source content and line offsets.
type FileBlob struct {
	FileID      int64
	ViewGen     int64
	FilePath    string
	Language    string
	Layer       Layer
	SHA256      string
	ByteLen     int
	LineCount   int
	Content     []byte
	LineOffsets []uint32
}

// FileDep records a directed file-level dependency edge for incremental invalidation.
type FileDep struct {
	ViewGen   int64
	SrcFileID int64
	DepFileID int64
	DepKind   string // "import" | "include" | "package_peer" | "config"
}

// Symbol represents a declaration-only symbol in Universal Symbol Contract v2.
type Symbol struct {
	SymPK         int64
	ViewGen       int64
	SymbolID      string
	Language      string
	Kind          string
	LangKind      string
	SubKind       string
	Name          string
	SimpleName    string
	QualifiedName string
	FileID        int64
	FilePath      string // populated on joins when available
	StartLine     int
	EndLine       int
	StartByte     int
	EndByte       int
	Layer         Layer
	ConfigMask    int64
	Visibility    string
	Signature     string
	DocSummary    string
	SearchTokens  string
	Provenance    ProvenanceTier
	InDegree      int
	OutDegree     int
	Authority     float64
	Hub           float64
	IsReachable   bool
	AttrsJSON     string
}

// Edge represents a typed, provenance-tagged directed relation between symbols.
type Edge struct {
	ViewGen      int64
	SrcPK        int64
	DstPK        int64
	KindID       EdgeKindID
	Line         int
	Count        int
	Provenance   ProvenanceTier
	DispatchKind string
	ConfigMask   int64
	IsCrossLayer bool
}

// StmtFact represents a compact control-flow or concurrency statement fact inside an owner symbol.
type StmtFact struct {
	OwnerPK   int64
	StmtOrd   int
	ParentOrd int
	FactKind  FactKindID
	StartLine int
	EndLine   int
	TargetPK  int64 // 0 means SQL NULL
	Flags     uint32
	MetaTag   string
}

// UnresolvedRef records a call or reference that could not be statically resolved.
type UnresolvedRef struct {
	ViewGen       int64
	SrcPK         int64
	Line          int
	WrittenTarget string
	Reason        string // "outside_scope" | "dynamic" | "macro_opaque" | "tool_error" | "no_match"
}

// ReachEntry stores precomputed depth-1..3 reverse reachability and ALT landmark distances.
type ReachEntry struct {
	ViewGen     int64
	TargetPK    int64
	D1PKs       []int64
	D2PKs       []int64
	D3Count     int
	Truncated   bool
	LandmarkFwd []uint16
	LandmarkRev []uint16
}

// ChangeRequest represents a normalized commit, PR, or ADR in the history DAG.
type ChangeRequest struct {
	CRID          string
	Repo          string
	PRNumber      *int
	Title         string
	IntentSummary string
	IntentSource  string // "pr" | "commit_msg" | "adr" | "inferred"
	AuthorRole    string
	CommittedAt   int64
	ParentCRIDs   []string
}

// SymbolChange links a cross-snapshot SymbolID to a ChangeRequest.
type SymbolChange struct {
	SymbolID   string
	CRID       string
	ChangeKind string // "added" | "modified" | "renamed" | "deleted"
	LinesDelta int
}

// VectorChunk stores an embedded text/code/rationale chunk for hybrid retrieval.
type VectorChunk struct {
	ChunkID        string
	SourceKind     string // "code" | "summary" | "pr" | "commit" | "adr" | "doc" | "invariant" | "policy" | "incident" | "decision"
	Language       string
	Title          string
	BodyText       string
	Verified       bool
	CreatedAt      int64
	EmbedModel     string
	Dims           int
	VecF32         []float32
	ContextPrefix  string
	SearchTokens   string
	SourcePath     string
	CommitSHA      string
	PRNumber       *int
	ValidFrom      int64
	ValidUntil     *int64
	SupersededBy   string
	RecordedAt     int64
	AuthorType     string // "deterministic" | "human_verified" | "llm_captured"
	RationaleSlot  string // "" | "goal" | "constraint" | "alternative" | "incident" | "business_rule" | "summary"
	LinkedCodeHash string
	DriftStatus    string // "fresh" | "suspect_drift" | "superseded"
	VecInt8        []int8
	VecScale       float32
}

// ChunkSymbolLink forms the bidirectional N:M bridge between VectorChunks and Symbols.
type ChunkSymbolLink struct {
	ChunkID    string
	SymbolID   string
	Role       string // "defines" | "part_of" | "motivates" | "constrains" | "changes" | "describes" | "tests" | "fixes_regression" | "supersedes" | "warns_against"
	Weight     float64
	Provenance string // "deterministic" | "git_hunk" | "human_verified" | "llm_cited"
}

// PendingDecision represents a proposed architectural or domain decision awaiting governance review.
type PendingDecision struct {
	DecisionID           string
	Title                string
	BodyText             string
	RationaleSlot        string
	SymbolIDsJSON        string
	SupersedesChunkID    string
	SourcePath           string
	CommitSHA            string
	Proposer             string
	Status               string // "pending" | "approved" | "rejected" | "revoked"
	ConflictWarningsJSON string
	ContentSHA256        string
	CreatedAt            int64
	ReviewedAt           *int64
	Reviewer             string
	ReviewNote           string
}

// DecisionAuditEntry records an immutable governance audit event for a PendingDecision.
type DecisionAuditEntry struct {
	AuditID       int64
	DecisionID    string
	Action        string
	Actor         string
	Reason        string
	ContentSHA256 string
	CreatedAt     int64
}

// SafetyFinding records a deterministic safety, liveness, logic, or security diagnostic.
type SafetyFinding struct {
	FindingID    int64
	ViewGen      int64
	SymPK        int64
	Category     string // "safety" | "liveness" | "security" | "logic" | "resource"
	RuleID       string
	Severity     string // "critical" | "high" | "medium" | "low"
	FileLine     int
	EvidenceJSON string
	Provenance   ProvenanceTier
}
