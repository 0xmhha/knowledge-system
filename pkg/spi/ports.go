package spi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

// ---------------------------------------------------------------------------
// Shared Storage DTOs (1:1 contract with storage adapters)
// ---------------------------------------------------------------------------

// SymbolSearchHit pairs a symbol with its FTS5 relevance scores.
type SymbolSearchHit struct {
	Symbol   model.Symbol
	Score    float64 // min-max normalized within this result set [0, 1]
	RawScore float64 // -bm25(symbol_fts), higher is stronger
}

// SymbolEdge pairs a connected Symbol with the connecting Edge.
type SymbolEdge struct {
	Symbol model.Symbol
	Edge   model.Edge
}

// SymbolChangeWithCR pairs a SymbolChange with its normalized ChangeRequest metadata.
type SymbolChangeWithCR struct {
	Change  model.SymbolChange
	Request model.ChangeRequest
}

// LinkedChunk pairs a ChunkSymbolLink with its VectorChunk payload.
type LinkedChunk struct {
	Link  model.ChunkSymbolLink
	Chunk model.VectorChunk
}

// VectorChunkSearchFilter constrains SearchVectorChunksFTS over metadata and bi-temporal validity.
type VectorChunkSearchFilter struct {
	SourceKinds       []string
	VerifiedOnly      bool
	AsOfUnix          int64
	IncludeSuperseded bool
	Limit             int
}

// VectorChunkFTSHit pairs a matched vector_chunks chunk_id with its positive BM25 score.
type VectorChunkFTSHit struct {
	ChunkID string
	Score   float64
}

// VectorChunkSlab holds compact metadata and quantized INT8 vector data for fast Stage-1 scans.
type VectorChunkSlab struct {
	ChunkID      string
	SourceKind   string
	Verified     bool
	ValidFrom    int64
	ValidUntil   *int64
	SupersededBy string
	DriftStatus  string
	SourcePath   string
	VecInt8      []int8
	VecScale     float32
	Dims         int
}

// StoreStats summarizes row counts for a view generation.
type StoreStats struct {
	ViewGen          int64
	FileBlobs        int
	FileDeps         int
	FileTrigrams     int
	Symbols          int
	SymbolsByLayer   map[model.Layer]int
	Edges            int
	StmtFacts        int
	UnresolvedRefs   int
	ReachEntries     int
	ChangeRequests   int
	SymbolChanges    int
	VectorChunks     int
	ChunkSymbolLinks int
	SafetyFindings   int
}

// FileTrigram represents one inverted-index posting list row in file_trigrams.
type FileTrigram struct {
	ViewGen        int64
	Layer          int
	Trigram        [3]byte
	PostingRoaring []byte
}

// ---------------------------------------------------------------------------
// Scope Policy Helpers
// ---------------------------------------------------------------------------

// ScopePolicy filters or transforms a BuildScope prior to indexing.
type ScopePolicy interface {
	Filter(scope BuildScope) BuildScope
}

// ScopePolicyFunc adapts a plain function to ScopePolicy.
type ScopePolicyFunc func(BuildScope) BuildScope

// Filter executes f(scope), or returns scope unchanged when f is nil.
func (f ScopePolicyFunc) Filter(scope BuildScope) BuildScope {
	if f == nil {
		return scope
	}
	return f(scope)
}

// LinkedOnlyPolicy excludes outside-layer files from BuildScope.Files so only
// files belonging to the linked build (production, test, generated) remain.
var LinkedOnlyPolicy ScopePolicy = ScopePolicyFunc(func(scope BuildScope) BuildScope {
	if len(scope.Files) == 0 {
		return scope
	}
	filtered := make([]ScopedFile, 0, len(scope.Files))
	for _, f := range scope.Files {
		if f.Layer == model.LayerOutside {
			continue
		}
		filtered = append(filtered, f)
	}
	scope.Files = filtered
	return scope
})

// ExcludePatternsPolicy returns a ScopePolicy that drops any file or explicit
// inclusion whose slash-normalized path (or basename) matches any of globs.
func ExcludePatternsPolicy(globs ...string) ScopePolicy {
	patterns := make([]string, 0, len(globs))
	for _, g := range globs {
		g = strings.TrimSpace(strings.ReplaceAll(g, "\\", "/"))
		if g != "" {
			patterns = append(patterns, g)
		}
	}
	return ScopePolicyFunc(func(scope BuildScope) BuildScope {
		if len(patterns) == 0 {
			return scope
		}
		if len(scope.Files) > 0 {
			filtered := make([]ScopedFile, 0, len(scope.Files))
			for _, f := range scope.Files {
				if !matchesAnyGlob(f.Path, patterns) {
					filtered = append(filtered, f)
				}
			}
			scope.Files = filtered
		}
		if len(scope.Inclusions) > 0 {
			filteredInc := make([]ExplicitInclude, 0, len(scope.Inclusions))
			for _, inc := range scope.Inclusions {
				if !matchesAnyGlob(inc.Path, patterns) {
					filteredInc = append(filteredInc, inc)
				}
			}
			scope.Inclusions = filteredInc
		}
		return scope
	})
}

func matchesAnyGlob(rawPath string, patterns []string) bool {
	norm := strings.TrimPrefix(strings.ReplaceAll(rawPath, "\\", "/"), "./")
	base := path.Base(norm)
	for _, pat := range patterns {
		if matchGlob(pat, norm) {
			return true
		}
		if !strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, base); ok {
				return true
			}
		}
	}
	return false
}

func matchGlob(pattern, target string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	if !strings.Contains(pattern, "**") {
		ok, _ := path.Match(pattern, target)
		return ok
	}
	patSegs := strings.Split(pattern, "/")
	tgtSegs := strings.Split(target, "/")
	return matchSegments(patSegs, tgtSegs)
}

func matchSegments(patSegs, tgtSegs []string) bool {
	for len(patSegs) > 0 {
		if patSegs[0] == "**" {
			patSegs = patSegs[1:]
			if len(patSegs) == 0 {
				return true
			}
			for i := 0; i <= len(tgtSegs); i++ {
				if matchSegments(patSegs, tgtSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(tgtSegs) == 0 {
			return false
		}
		ok, err := path.Match(patSegs[0], tgtSegs[0])
		if err != nil || !ok {
			return false
		}
		patSegs = patSegs[1:]
		tgtSegs = tgtSegs[1:]
	}
	return len(tgtSegs) == 0
}

// ---------------------------------------------------------------------------
// Incremental Delta Types
// ---------------------------------------------------------------------------

// GraphDelta describes file- and symbol-level changes produced by a build.
type GraphDelta struct {
	ViewGen          int64
	ParentGen        int64
	AddedFiles       []string
	ModifiedFiles    []string
	DeletedFiles     []string
	AddedSymbols     []model.Symbol
	UpdatedSymbols   []model.Symbol
	DeletedSymbolIDs []string
	IsCold           bool
}

// DocDelta describes documentation path changes between ingestion runs.
type DocDelta struct {
	AddedPaths    []string
	ModifiedPaths []string
	DeletedPaths  []string
}

// GitDelta describes newly ingested commits from git history.
type GitDelta struct {
	AddedCommits []string
}

// ---------------------------------------------------------------------------
// Narrow Hexagonal Storage Ports
// ---------------------------------------------------------------------------

// GraphReader defines read-only queries against a symbol/edge/file graph store.
type GraphReader interface {
	ActiveViewGen() (int64, error)
	GetViewGen(viewGen int64) (model.ViewGeneration, error)
	GetSymbolByID(viewGen int64, symbolID string) (model.Symbol, bool, error)
	GetSymbolByPK(symPK int64) (model.Symbol, bool, error)
	FindSymbolsBySimpleName(viewGen int64, simpleName string, layer model.Layer, ignoreCase bool, limit int) ([]model.Symbol, error)
	FindSymbolsByQName(viewGen int64, qname string, limit int) ([]model.Symbol, error)
	SearchSymbolFTS(viewGen int64, query string, layer model.Layer, limit int) ([]SymbolSearchHit, error)
	GetEdgesBySrc(viewGen int64, srcPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error)
	GetEdgesByDst(viewGen int64, dstPK int64, kinds []model.EdgeKindID, includeCrossLayer bool) ([]model.Edge, error)
	GetCallers(viewGen int64, dstPK int64, includeCrossLayer bool, limit int) ([]SymbolEdge, error)
	GetCallees(viewGen int64, srcPK int64, includeCrossLayer bool, limit int) ([]SymbolEdge, error)
	GetStmtFacts(ownerPK int64) ([]model.StmtFact, error)
	GetUnresolvedRefs(viewGen int64, srcPK int64) ([]model.UnresolvedRef, error)
	GetReach(viewGen int64, targetPK int64) (model.ReachEntry, bool, error)
	GetFileBlob(viewGen int64, fileID int64) (model.FileBlob, bool, error)
	GetFileBlobByPath(viewGen int64, filePath string) (model.FileBlob, bool, error)
	GetFileLines(viewGen int64, fileID int64, startLine, endLine int) (string, error)
	GetTrigramPostings(viewGen int64, layer int, tri [3]byte) ([]uint32, error)
	GetFileDeps(viewGen int64, srcFileID int64) ([]model.FileDep, error)
	GetReverseFileDeps(viewGen int64, depFileID int64) ([]model.FileDep, error)
	GetSymbolChanges(symbolID string, beforeUnix int64, limit int) ([]SymbolChangeWithCR, error)
	GetSafetyFindings(viewGen int64, symPK int64) ([]model.SafetyFinding, error)
	ListChangeRequestIDs() (map[string]struct{}, error)
	GetManifest() (map[string]string, error)
	GetManifestKey(key string) (string, bool, error)
	Stats(viewGen int64) (StoreStats, error)
	ListSymbols(viewGen int64) ([]model.Symbol, error)
	ListEdges(viewGen int64) ([]model.Edge, error)
	ListFileBlobs(viewGen int64) ([]model.FileBlob, error)
}

// GraphWriter defines write operations for publishing graph generations and facts.
type GraphWriter interface {
	BeginViewGen(parentGen int64, commitSHA string, incremental bool) (int64, error)
	PublishViewGen(viewGen int64) error
	InsertBuildConfig(cfg model.BuildConfig) error
	InsertFileBlobs(blobs []model.FileBlob) error
	InsertFileDeps(deps []model.FileDep) error
	InsertFileTrigrams(rows []FileTrigram) error
	InsertSymbols(syms []model.Symbol) error
	InsertEdges(edges []model.Edge) error
	InsertStmtFacts(facts []model.StmtFact) error
	InsertUnresolvedRefs(refs []model.UnresolvedRef) error
	InsertReachEntries(entries []model.ReachEntry) error
	InsertSafetyFindings(findings []model.SafetyFinding) error
	RebuildSymbolFTS(viewGen int64) error
	SetManifest(kv map[string]string) error
	SetManifestKey(key, value string) error
}

// GraphStore combines GraphReader, GraphWriter, and resource cleanup.
type GraphStore interface {
	GraphReader
	GraphWriter
	Close() error
}

// VectorReader defines read-only queries over vector chunks and symbol links.
type VectorReader interface {
	GetLinkedChunksForSymbol(symbolID string, roles []string, limit int) ([]LinkedChunk, error)
	SearchVectorChunksFTS(query string, f VectorChunkSearchFilter) ([]VectorChunkFTSHit, error)
	// GetVectorChunksByIDs hydrates stored VectorChunk rows by ID in input order.
	// Direct ID hydration returns raw stored rows (including quarantined_untrusted
	// chunks) for governance and inspection; retrieval callers MUST filter
	// quarantined rows before returning results to agents.
	GetVectorChunksByIDs(chunkIDs []string) ([]model.VectorChunk, error)
	ListVectorChunkSlabs() ([]VectorChunkSlab, error)
	DetectVectorEmbedConfig() (embedModel string, dims int, totalChunks int64, err error)
}

// VectorWriter defines mutations over vector chunks, symbol links, and drift markers.
type VectorWriter interface {
	InsertVectorChunks(chunks []model.VectorChunk) error
	DeleteVectorChunk(chunkID string) error
	DeleteVectorChunksByPath(sourcePath string) (int64, error)
	DeleteDeterministicVectorChunksByPathAndKinds(sourcePath string, sourceKinds []string) (int64, error)
	InsertChunkSymbolLinks(links []model.ChunkSymbolLink) error
	PurgeDanglingChunkSymbolLinks(viewGen int64) (int64, error)
	MarkDriftSuspectBySymbol(symbolID, newCodeHash string) (int64, error)
	MarkDriftOrphanedBySymbol(symbolID string) (int64, error)
	SupersedeVectorChunk(oldChunkID, newChunkID string, atUnix int64) error
	RebuildVectorChunksFTS() error
}

// VectorStore combines VectorReader, VectorWriter, and resource cleanup.
type VectorStore interface {
	VectorReader
	VectorWriter
	Close() error
}

// ---------------------------------------------------------------------------
// Governance & Ontology Ports
// ---------------------------------------------------------------------------

// GovernanceProposal represents a quarantined architectural or domain decision
// proposal awaiting human review.
type GovernanceProposal struct {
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

// GovernanceAuditEntry records an immutable hash-chained audit event for a GovernanceProposal.
type GovernanceAuditEntry struct {
	AuditID       int64
	DecisionID    string
	Action        string
	Actor         string
	Reason        string
	ContentSHA256 string
	CreatedAt     int64
	PrevHash      string
	EntryHash     string
	PayloadSHA256 string
}

// AuditGenesisHash is the prev_hash of the first hash-chained audit entry.
const AuditGenesisHash = "genesis"

// AuditHMACPrefix tags entry_hash values computed with AuditEntryHMAC.
const AuditHMACPrefix = "hmac-v2:"

// AuditChainVerification summarizes the outcome of verifying an audit log chain.
type AuditChainVerification struct {
	Valid    bool   `json:"valid"`
	Entries  int    `json:"entries"`
	HeadHash string `json:"head_hash"`
}

var (
	// ErrDecisionNotFound is wrapped by GovernanceStore lifecycle methods when no
	// proposal exists for the requested decision_id.
	ErrDecisionNotFound = errors.New("governance: decision not found")
	// ErrInvalidTransition is wrapped by GovernanceStore lifecycle methods when a
	// proposal is not in the status the requested transition starts from.
	ErrInvalidTransition = errors.New("governance: invalid decision status transition")
)

// GovernanceAuditNote is the action and reason StageDecision records in the
// audit entry it writes together with a proposal.
type GovernanceAuditNote struct {
	Action string
	Reason string
}

// PendingDecisionCounts reports pending-queue counts observed inside the
// StageDecision write transaction.
type PendingDecisionCounts struct {
	// SameContent counts pending proposals whose content_sha256 equals the new proposal's.
	SameContent int
	// SameProposer counts pending proposals whose proposer equals the new proposal's.
	SameProposer int
	// Total counts all pending proposals.
	Total int
}

// StageAdmission decides inside the StageDecision write transaction whether a
// proposal may be inserted. It must not call back into the store. A non-nil
// error aborts the stage and is returned to the StageDecision caller unchanged.
type StageAdmission func(PendingDecisionCounts) error

// DecisionPromotion is the active vector state written when a decision is approved.
type DecisionPromotion struct {
	// Chunk is upserted into the active vector index, including its full-text row.
	Chunk model.VectorChunk
	// Links anchor Chunk to symbols; a link with the same (chunk, symbol, role) key is replaced.
	Links []model.ChunkSymbolLink
	// SupersedesChunkID, when non-empty, names a chunk whose validity window is
	// closed and which is marked superseded by Chunk. A missing chunk is ignored.
	SupersedesChunkID string
}

// GovernanceStore persists quarantined decision proposals and their tamper-evident audit log.
//
// Every write appends a hash-chained decision_audit_log entry whose hashes are
// computed with AuditPayloadSHA256 and AuditEntryHash. Lifecycle methods wrap
// ErrDecisionNotFound and ErrInvalidTransition so callers can branch with
// errors.Is. PromoteDecision and RevokeDecision also write the active vector
// index, so the VectorStore a caller reads must be backed by the same store.
type GovernanceStore interface {
	// ProposeDecision inserts proposal with a 'staged' audit entry and no admission checks.
	ProposeDecision(proposal GovernanceProposal) error
	// StageDecision inserts proposal and one audit entry (note.Action by
	// proposal.Proposer with note.Reason) in a single transaction. A non-nil
	// admit runs inside that transaction before the insert.
	StageDecision(ctx context.Context, proposal GovernanceProposal, note GovernanceAuditNote, admit StageAdmission) error
	GetPendingDecision(decisionID string) (GovernanceProposal, bool, error)
	ListPendingDecisions(status string, limit int) ([]GovernanceProposal, error)
	ApprovePendingDecision(decisionID, reviewer, reviewNote string, atUnix int64) error
	// PromoteDecision moves a pending decision to 'approved', writes promotion
	// into the active vector index, and appends an 'approved' audit entry in a
	// single transaction.
	PromoteDecision(ctx context.Context, decisionID, reviewer, reviewNote string, atUnix int64, promotion DecisionPromotion) error
	RejectPendingDecision(decisionID, reviewer, reason string, atUnix int64) error
	// RevokeDecision moves an approved decision to 'revoked' and appends a
	// 'revoked' audit entry in a single transaction. When demoteChunkID is
	// non-empty the same transaction restores the chunks it superseded and
	// deletes it together with its full-text row and symbol links.
	RevokeDecision(ctx context.Context, decisionID, actor, reason string, atUnix int64, demoteChunkID string) error
	// AppendAuditEvent appends one audit entry from entry's DecisionID, Action,
	// Actor, Reason, ContentSHA256, and CreatedAt; the store assigns AuditID and
	// computes the hash fields.
	AppendAuditEvent(ctx context.Context, entry GovernanceAuditEntry) error
	ListAuditLog(decisionID string, limit int) ([]GovernanceAuditEntry, error)
	VerifyAuditChain() error
	Close() error
}

type auditPayload struct {
	Reason        string `json:"reason"`
	ContentSHA256 string `json:"content_sha256"`
}

// AuditPayloadSHA256 returns the payload_sha256 of an audit entry: the SHA-256
// hex digest of the JSON object {"reason":reason,"content_sha256":contentSHA256}.
func AuditPayloadSHA256(reason, contentSHA256 string) string {
	// json.Marshal cannot fail for a struct of two strings.
	detailsJSON, _ := json.Marshal(auditPayload{Reason: reason, ContentSHA256: contentSHA256})
	sum := sha256.Sum256(detailsJSON)
	return hex.EncodeToString(sum[:])
}

// AuditEntryHash returns the entry_hash of an audit entry: the SHA-256 hex
// digest of prevHash|decisionID|action|actor|atUnix|payloadSHA256.
func AuditEntryHash(prevHash, decisionID, action, actor string, atUnix int64, payloadSHA256 string) string {
	raw := prevHash + "|" + decisionID + "|" + action + "|" + actor + "|" + strconv.FormatInt(atUnix, 10) + "|" + payloadSHA256
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AuditEntryHMAC returns a length-prefixed HMAC-SHA256 audit entry digest
// tagged with AuditHMACPrefix ("hmac-v2:<hex>") to prevent delimiter collisions
// across fields and allow keyed verification against external secrets.
func AuditEntryHMAC(key []byte, prevHash, decisionID, action, actor, timestamp, payloadSHA256 string) string {
	mac := hmac.New(sha256.New, key)
	writeLengthPrefixedAuditFields(mac, "cks-audit-hmac-v2", prevHash, decisionID, action, actor, timestamp, payloadSHA256)
	return AuditHMACPrefix + hex.EncodeToString(mac.Sum(nil))
}

func writeLengthPrefixedAuditFields(w io.Writer, fields ...string) {
	var lenBuf [4]byte
	for _, f := range fields {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(f)))
		_, _ = w.Write(lenBuf[:])
		_, _ = w.Write([]byte(f))
	}
}

// VerifyAuditEntries walks entries in insertion order and verifies the audit
// hash chain. Leading legacy unhashed rows are skipped; v1 SHA-256 entries
// verify with or without key; hmac-v2 entries require key and constant-time HMAC check.
func VerifyAuditEntries(entries []GovernanceAuditEntry, key []byte) (AuditChainVerification, error) {
	res := AuditChainVerification{Entries: len(entries)}
	expectedPrev := AuditGenesisHash
	seenHashed := false
	for _, e := range entries {
		if !seenHashed && e.EntryHash == "" && e.PrevHash == "" && e.PayloadSHA256 == "" {
			continue
		}
		seenHashed = true
		if e.PrevHash != expectedPrev {
			return res, fmt.Errorf("governance: audit chain broken at audit_id %d: prev_hash %q != expected %q",
				e.AuditID, e.PrevHash, expectedPrev)
		}
		if e.PayloadSHA256 != AuditPayloadSHA256(e.Reason, e.ContentSHA256) {
			return res, fmt.Errorf("governance: audit payload tamper detected at audit_id %d: payload_sha256 mismatch", e.AuditID)
		}
		if err := verifySingleAuditEntryHash(e, key); err != nil {
			return res, err
		}
		expectedPrev = e.EntryHash
		res.HeadHash = e.EntryHash
	}
	res.Valid = true
	return res, nil
}

func verifySingleAuditEntryHash(e GovernanceAuditEntry, key []byte) error {
	if strings.HasPrefix(e.EntryHash, AuditHMACPrefix) {
		if len(key) == 0 {
			return fmt.Errorf("governance: audit entry %d requires HMAC key for hmac-v2 verification", e.AuditID)
		}
		want := AuditEntryHMAC(key, e.PrevHash, e.DecisionID, e.Action, e.Actor, strconv.FormatInt(e.CreatedAt, 10), e.PayloadSHA256)
		if !hmac.Equal([]byte(e.EntryHash), []byte(want)) {
			return fmt.Errorf("governance: audit entry tamper detected at audit_id %d: hmac mismatch", e.AuditID)
		}
		return nil
	}
	if e.EntryHash != AuditEntryHash(e.PrevHash, e.DecisionID, e.Action, e.Actor, e.CreatedAt, e.PayloadSHA256) {
		return fmt.Errorf("governance: audit entry tamper detected at audit_id %d: entry_hash mismatch", e.AuditID)
	}
	return nil
}

// NormalizeProposal canonicalizes a GovernanceProposal before persistence in
// StageDecision across all storage backends.
func NormalizeProposal(proposal GovernanceProposal) (GovernanceProposal, error) {
	p := proposal
	if proposal.ReviewedAt != nil {
		v := *proposal.ReviewedAt
		p.ReviewedAt = &v
	}
	p.DecisionID = strings.TrimSpace(p.DecisionID)
	if p.DecisionID == "" {
		return p, errors.New("decision_id is required")
	}
	p.Title = strings.TrimSpace(p.Title)
	p.BodyText = strings.TrimSpace(p.BodyText)
	if p.Title == "" && p.BodyText == "" {
		return p, errors.New("title or body_text is required")
	}
	if p.BodyText == "" {
		p.BodyText = p.Title
	}
	p.Status = strings.ToLower(strings.TrimSpace(p.Status))
	if p.Status == "" {
		p.Status = "pending"
	}
	switch p.Status {
	case "pending", "approved", "rejected", "revoked":
	default:
		return p, fmt.Errorf("invalid status %q", p.Status)
	}
	p.SymbolIDsJSON = strings.TrimSpace(p.SymbolIDsJSON)
	if p.SymbolIDsJSON == "" {
		p.SymbolIDsJSON = "[]"
	}
	p.ConflictWarningsJSON = strings.TrimSpace(p.ConflictWarningsJSON)
	if p.ConflictWarningsJSON == "" {
		p.ConflictWarningsJSON = "[]"
	}
	if p.CreatedAt <= 0 {
		p.CreatedAt = time.Now().UTC().Unix()
	}
	return p, nil
}

// OntologyConcept represents a domain concept, invariant, or architectural boundary.
type OntologyConcept struct {
	ConceptID   string
	Name        string
	Kind        string
	Description string
	ParentID    string
	PackID      string
	PackVersion string
	Status      string
	ReviewedBy  string
	AttrsJSON   string
	CreatedAt   int64
	UpdatedAt   int64
}

// OntologyTerm represents a multilingual or alias term mapped to an OntologyConcept.
type OntologyTerm struct {
	TermID    string
	ConceptID string
	Lang      string
	Value     string
	Preferred bool
}

// OntologyRequirement represents a domain or architectural requirement tied to concepts.
type OntologyRequirement struct {
	RequirementID  string
	PackID         string
	Title          string
	Statement      string
	Status         string
	ConceptIDsJSON string
	CriteriaJSON   string
	ReviewedBy     string
	CreatedAt      int64
}

// OntologyEvidenceSpan represents a source code or document span backing an ontology claim.
type OntologyEvidenceSpan struct {
	EvidenceID    string
	Kind          string
	Path          string
	StartLine     int
	EndLine       int
	ContentSHA256 string
	SymbolID      string
	ChunkID       string
	CreatedAt     int64
}

// OntologyAssertion links an OntologyConcept to a canonical SymbolID or object with a typed predicate.
type OntologyAssertion struct {
	AssertionID string
	ConceptID   string
	SymbolID    string
	ObjectID    string
	Predicate   string
	Confidence  float64
	Provenance  string
	Evidence    string
	EvidenceID  string
	Status      string
	DriftStatus string
	ReviewedBy  string
	CreatedAt   int64
}

// OntologyStore provides a port for ontology concepts, terms, requirements, evidence spans, and assertions.
type OntologyStore interface {
	UpsertConcept(concept OntologyConcept) error
	GetConcept(conceptID string) (OntologyConcept, bool, error)
	ListConcepts(kind string, limit int) ([]OntologyConcept, error)
	UpsertTerm(term OntologyTerm) error
	ListTermsForConcept(conceptID string) ([]OntologyTerm, error)
	FindTerms(normalizedQuery string) ([]OntologyTerm, error)
	ListAllTerms() ([]OntologyTerm, error)
	UpsertRequirement(req OntologyRequirement) error
	ListRequirements(status string, limit int) ([]OntologyRequirement, error)
	UpsertEvidenceSpan(span OntologyEvidenceSpan) error
	GetEvidenceSpan(evidenceID string) (OntologyEvidenceSpan, bool, error)
	UpsertAssertion(assertion OntologyAssertion) error
	ListAssertionsForSymbol(symbolID string) ([]OntologyAssertion, error)
	ListAssertions(status string, limit int) ([]OntologyAssertion, error)
	UpdateAssertionStatus(assertionID, status, reviewer string) error
	MarkAssertionDriftBySymbol(symbolID, driftStatus string) (int64, error)
	Close() error
}

// ---------------------------------------------------------------------------
// Vector / AI Extension Ports
// ---------------------------------------------------------------------------

// Embedder produces dense float32 embeddings for text and code snippets.
type Embedder interface {
	ModelName() string
	Dims() int
	Embed(ctx context.Context, text string) ([]float32, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
}

// QueryEmbedder extends Embedder for asymmetric models whose query embedding
// differs from passage embedding.
type QueryEmbedder interface {
	Embedder
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// ChunkInput provides symbol metadata and graph neighborhood context to a Chunker.
type ChunkInput struct {
	Symbol     model.Symbol
	FilePath   string
	SourceBody string
	Callers    []string
	Callees    []string
	ViewGen    int64
}

// Chunker transforms a symbol and its context into embeddable VectorChunks.
type Chunker interface {
	ChunkSymbol(ctx context.Context, in ChunkInput) ([]model.VectorChunk, error)
}

// RerankCandidate represents a retrieved candidate passed into a Reranker.
type RerankCandidate struct {
	ChunkID string
	Text    string
	Title   string
	Score   float64
}

// Reranker rescores and reorders retrieval candidates against a query.
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []RerankCandidate) ([]RerankCandidate, error)
}
