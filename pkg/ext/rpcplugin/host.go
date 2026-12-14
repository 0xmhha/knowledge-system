package rpcplugin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/0xmhha/knowledge-system/pkg/ext"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/redact"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// StatusSnapshot matches the v2 workspace status telemetry contract without
// exposing any database file path or handle to external plugins.
type StatusSnapshot struct {
	ViewGen            int64  `json:"view_gen"`
	CommitSHA          string `json:"commit_sha"`
	Files              int    `json:"files"`
	Symbols            int    `json:"symbols"`
	Edges              int    `json:"edges"`
	VectorChunks       int    `json:"vector_chunks"`
	ChunkSymbolLinks   int    `json:"chunk_symbol_links"`
	ChangeRequests     int    `json:"change_requests"`
	SafetyFindings     int    `json:"safety_findings"`
	PendingDecisions   int    `json:"pending_decisions"`
	ApprovedDecisions  int    `json:"approved_decisions"`
	SuspectDriftChunks int    `json:"suspect_drift_chunks"`
	EmbedModel         string `json:"embed_model"`
	EmbedDim           int    `json:"embed_dim"`
}

// HostBackend wires narrow read-only SPI readers and a quarantined ProposalSink
// into HostServer.
type HostBackend struct {
	Graph          spi.GraphReader
	Vector         spi.VectorReader
	Governance     spi.GovernanceStore
	Ontology       spi.OntologyStore
	Sink           ext.ProposalSink
	StatusProvider func(ctx context.Context) (StatusSnapshot, error)
}

// HostOptions configures framing and identity defaults for HostServer.
type HostOptions struct {
	MaxFrameBytes   int
	DefaultProposer string
	PluginBinary    string
	BoundPrincipal  string
}

// HostServer serves CKS-EXT-1 read-only and proposal-only JSON-RPC 2.0 requests
// over stdio or direct HandleRequest calls.
type HostServer struct {
	backend         HostBackend
	maxFrameBytes   int
	defaultProposer string
	binaryHash      string
	principalMu     sync.RWMutex
	boundPrincipal  string
	principalLocked bool
}

// ComputeBinarySHA256 computes the SHA-256 hex digest of binaryPath's contents,
// falling back to SHA-256 of the path string when the file cannot be read.
func ComputeBinarySHA256(binaryPath string) string {
	trimmed := strings.TrimSpace(binaryPath)
	if trimmed == "" {
		sum := sha256.Sum256(nil)
		return hex.EncodeToString(sum[:])
	}
	resolved := trimmed
	if _, err := os.Stat(resolved); err != nil {
		if looked, lerr := exec.LookPath(trimmed); lerr == nil {
			resolved = looked
		}
	}
	if f, err := os.Open(resolved); err == nil {
		defer func() { _ = f.Close() }()
		if info, serr := f.Stat(); serr == nil && info.Mode().IsRegular() {
			h := sha256.New()
			if _, cerr := io.Copy(h, f); cerr == nil {
				return hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

// FormatPluginPrincipal returns a host-bound principal string
// "ext:<manifestName>@<binarySHA256[:12]>".
func FormatPluginPrincipal(manifestName, binarySHA256 string) string {
	cleanName := sanitizePluginPrincipalName(manifestName)
	hashHex := strings.ToLower(strings.TrimSpace(binarySHA256))
	if len(hashHex) < 12 {
		sum := sha256.Sum256([]byte(hashHex))
		hashHex = hex.EncodeToString(sum[:])
	}
	return "ext:" + cleanName + "@" + hashHex[:12]
}

// ComputePluginPrincipal hashes binaryPath and returns "ext:<manifestName>@<binarySHA256[:12]>".
func ComputePluginPrincipal(manifestName, binaryPath string) string {
	return FormatPluginPrincipal(manifestName, ComputeBinarySHA256(binaryPath))
}

func sanitizePluginPrincipalName(name string) string {
	trimmed := strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	clean := strings.Trim(b.String(), "_")
	if clean == "" {
		return "plugin"
	}
	return clean
}

// NewHostServer creates a HostServer. If backend.Sink is nil and a GovernanceStore
// or OntologyStore is provided, it automatically constructs a QuarantineProposalSink.
func NewHostServer(backend HostBackend, opts HostOptions) *HostServer {
	maxBytes := opts.MaxFrameBytes
	if maxBytes <= 0 {
		maxBytes = MaxFrameBytes
	}
	proposer := strings.TrimSpace(opts.DefaultProposer)
	if proposer == "" {
		proposer = "rpcplugin"
	}
	hashTarget := strings.TrimSpace(opts.PluginBinary)
	if hashTarget == "" {
		hashTarget = proposer
	}
	binaryHash := ComputeBinarySHA256(hashTarget)
	bound := strings.TrimSpace(opts.BoundPrincipal)
	locked := bound != ""
	if !locked {
		bound = FormatPluginPrincipal(proposer, binaryHash)
	}
	if backend.Sink == nil && (backend.Governance != nil || backend.Ontology != nil) {
		backend.Sink = ext.NewQuarantineProposalSink(backend.Governance, backend.Ontology, nil)
	}
	return &HostServer{
		backend:         backend,
		maxFrameBytes:   maxBytes,
		defaultProposer: proposer,
		binaryHash:      binaryHash,
		boundPrincipal:  bound,
		principalLocked: locked,
	}
}

// Principal returns the host-assigned rate-limit and audit actor principal for this HostServer.
func (s *HostServer) Principal() string {
	if s == nil {
		return ""
	}
	s.principalMu.RLock()
	defer s.principalMu.RUnlock()
	return s.boundPrincipal
}

// SetBoundPrincipal updates the host-bound principal after manifest validation.
func (s *HostServer) SetBoundPrincipal(principal string) {
	if s == nil {
		return
	}
	trimmed := strings.TrimSpace(principal)
	if trimmed == "" {
		return
	}
	s.principalMu.Lock()
	s.boundPrincipal = trimmed
	s.principalLocked = true
	s.principalMu.Unlock()
}

// ServeStdio reads bounded NDJSON JSON-RPC 2.0 frames from in, dispatches each
// request via HandleRequest, and writes responses to out until EOF or error.
func (s *HostServer) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if in == nil || out == nil {
		return errors.New("rpcplugin: stdio streams must not be nil")
	}

	br := bufio.NewReaderSize(in, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		frame, err := ReadMessage(br, s.maxFrameBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if errors.Is(err, ErrFrameTooLarge) {
				_ = WriteMessageWithLimit(out, errorResponse(nil, CodeInvalidRequest, "frame exceeds maximum allowed size", nil), s.maxFrameBytes)
				return err
			}
			return err
		}

		var req Request
		if err := json.Unmarshal(frame, &req); err != nil {
			if werr := WriteMessageWithLimit(out, errorResponse(nil, CodeParseError, "parse error", nil), s.maxFrameBytes); werr != nil {
				return werr
			}
			continue
		}

		resp := s.HandleRequest(ctx, req)
		if werr := WriteMessageWithLimit(out, resp, s.maxFrameBytes); werr != nil {
			return werr
		}
	}
}

// HandleRequest dispatches a single JSON-RPC 2.0 request against the strict
// CKS-EXT-1 allowlist. Unknown, write, promote, or SQL methods return -32601.
func (s *HostServer) HandleRequest(ctx context.Context, req Request) Response {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.JSONRPC != JSONRPCVersion {
		return errorResponse(req.ID, CodeInvalidRequest, "invalid jsonrpc version", nil)
	}
	if err := ctx.Err(); err != nil {
		pub := redact.SanitizeError(req.Method, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}

	switch req.Method {
	case MethodHandshake:
		return s.handleHandshake(req)
	case MethodHostGetStatus:
		return s.handleGetStatus(ctx, req)
	case MethodHostLocateSymbols:
		return s.handleLocateSymbols(ctx, req)
	case MethodHostSearchVector:
		return s.handleSearchVector(ctx, req)
	case MethodHostListPending:
		return s.handleListPending(ctx, req)
	case MethodHostListConcepts:
		return s.handleListConcepts(ctx, req)
	case MethodHostProposeDecision:
		return s.handleProposeDecision(ctx, req)
	case MethodHostProposeAssertion:
		return s.handleProposeAssertion(ctx, req)
	default:
		return errorResponse(req.ID, CodeMethodNotFound, "method not found", nil)
	}
}

func (s *HostServer) handleHandshake(req Request) Response {
	if len(bytes.TrimSpace(req.Params)) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		var manifest ext.ExtensionManifest
		if err := json.Unmarshal(req.Params, &manifest); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, "invalid handshake manifest", nil)
		}
		if err := manifest.Validate(); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, redact.RedactText(err.Error()), nil)
		}
		s.principalMu.Lock()
		if !s.principalLocked {
			s.boundPrincipal = FormatPluginPrincipal(manifest.Name, s.binaryHash)
			s.principalLocked = true
		}
		s.principalMu.Unlock()
	}

	return resultResponse(req.ID, map[string]any{
		"protocol":        ext.ProtocolCKSEXT1,
		"read_only":       true,
		"propose_only":    true,
		"max_frame_bytes": s.maxFrameBytes,
		"allowed_methods": []string{
			MethodHandshake,
			MethodHostGetStatus,
			MethodHostLocateSymbols,
			MethodHostSearchVector,
			MethodHostListPending,
			MethodHostListConcepts,
			MethodHostProposeDecision,
			MethodHostProposeAssertion,
		},
	})
}

func (s *HostServer) handleGetStatus(ctx context.Context, req Request) Response {
	snap, err := s.computeStatusSnapshot(ctx)
	if err != nil {
		pub := redact.SanitizeError(MethodHostGetStatus, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}
	return resultResponse(req.ID, snap)
}

func (s *HostServer) computeStatusSnapshot(ctx context.Context) (StatusSnapshot, error) {
	if s.backend.StatusProvider != nil {
		return s.backend.StatusProvider(ctx)
	}

	var snap StatusSnapshot
	if s.backend.Graph != nil {
		vg, err := s.backend.Graph.ActiveViewGen()
		if err != nil {
			return StatusSnapshot{}, err
		}
		snap.ViewGen = vg
		if vg > 0 {
			meta, err := s.backend.Graph.GetViewGen(vg)
			if err != nil {
				return StatusSnapshot{}, err
			}
			snap.CommitSHA = meta.CommitSHA

			stats, err := s.backend.Graph.Stats(vg)
			if err != nil {
				return StatusSnapshot{}, err
			}
			snap.Files = stats.FileBlobs
			snap.Symbols = stats.Symbols
			snap.Edges = stats.Edges
			snap.VectorChunks = stats.VectorChunks
			snap.ChunkSymbolLinks = stats.ChunkSymbolLinks
			snap.ChangeRequests = stats.ChangeRequests
			snap.SafetyFindings = stats.SafetyFindings
		}
	}

	if s.backend.Vector != nil {
		embedModel, dims, totalChunks, err := s.backend.Vector.DetectVectorEmbedConfig()
		if err != nil {
			return StatusSnapshot{}, err
		}
		snap.EmbedModel = embedModel
		snap.EmbedDim = dims
		if snap.VectorChunks == 0 {
			snap.VectorChunks = int(totalChunks)
		}

		slabs, err := s.backend.Vector.ListVectorChunkSlabs()
		if err != nil {
			return StatusSnapshot{}, err
		}
		for _, slab := range slabs {
			if slab.DriftStatus == "suspect_drift" {
				snap.SuspectDriftChunks++
			}
		}
	}

	if s.backend.Governance != nil {
		pending, err := s.backend.Governance.ListPendingDecisions("pending", 10000)
		if err != nil {
			return StatusSnapshot{}, err
		}
		snap.PendingDecisions = len(pending)

		approved, err := s.backend.Governance.ListPendingDecisions("approved", 10000)
		if err != nil {
			return StatusSnapshot{}, err
		}
		snap.ApprovedDecisions = len(approved)
	}

	return snap, nil
}

func (s *HostServer) handleLocateSymbols(ctx context.Context, req Request) Response {
	if s.backend.Graph == nil {
		return errorResponse(req.ID, CodeInternalError, "graph reader unavailable", nil)
	}
	var params struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
		Layer string `json:"layer"`
	}
	if err := decodeParams(req.Params, &params); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "invalid parameters", nil)
	}
	limit := clampLimit(params.Limit, 20, 200)

	vg, err := s.backend.Graph.ActiveViewGen()
	if err != nil {
		pub := redact.SanitizeError(MethodHostLocateSymbols, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}
	hits, err := s.backend.Graph.SearchSymbolFTS(vg, params.Query, model.Layer(params.Layer), limit)
	if err != nil {
		pub := redact.SanitizeError(MethodHostLocateSymbols, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}
	return resultResponse(req.ID, map[string]any{
		"view_gen": vg,
		"hits":     hits,
	})
}

func (s *HostServer) handleSearchVector(ctx context.Context, req Request) Response {
	if s.backend.Vector == nil {
		return errorResponse(req.ID, CodeInternalError, "vector reader unavailable", nil)
	}
	var params struct {
		Query        string   `json:"query"`
		Limit        int      `json:"limit"`
		VerifiedOnly bool     `json:"verified_only"`
		SourceKinds  []string `json:"source_kinds"`
	}
	if err := decodeParams(req.Params, &params); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "invalid parameters", nil)
	}
	limit := clampLimit(params.Limit, 20, 200)

	hits, err := s.backend.Vector.SearchVectorChunksFTS(params.Query, spi.VectorChunkSearchFilter{
		SourceKinds:  params.SourceKinds,
		VerifiedOnly: params.VerifiedOnly,
		Limit:        limit,
	})
	if err != nil {
		pub := redact.SanitizeError(MethodHostSearchVector, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}
	return resultResponse(req.ID, map[string]any{
		"hits": hits,
	})
}

func (s *HostServer) handleListPending(ctx context.Context, req Request) Response {
	if s.backend.Governance == nil {
		return errorResponse(req.ID, CodeInternalError, "governance store unavailable", nil)
	}
	var params struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if len(bytes.TrimSpace(req.Params)) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		if err := decodeParams(req.Params, &params); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, "invalid parameters", nil)
		}
	}
	status := strings.TrimSpace(params.Status)
	if status == "" {
		status = "pending"
	}
	limit := clampLimit(params.Limit, 50, 500)

	items, err := s.backend.Governance.ListPendingDecisions(status, limit)
	if err != nil {
		pub := redact.SanitizeError(MethodHostListPending, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}
	return resultResponse(req.ID, map[string]any{
		"decisions": items,
	})
}

func (s *HostServer) handleListConcepts(ctx context.Context, req Request) Response {
	if s.backend.Ontology == nil {
		return errorResponse(req.ID, CodeInternalError, "ontology store unavailable", nil)
	}
	var params struct {
		Kind  string `json:"kind"`
		Limit int    `json:"limit"`
	}
	if len(bytes.TrimSpace(req.Params)) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		if err := decodeParams(req.Params, &params); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, "invalid parameters", nil)
		}
	}
	limit := clampLimit(params.Limit, 100, 500)

	concepts, err := s.backend.Ontology.ListConcepts(params.Kind, limit)
	if err != nil {
		pub := redact.SanitizeError(MethodHostListConcepts, err)
		return errorResponse(req.ID, CodeInternalError, pub.Error(), nil)
	}
	return resultResponse(req.ID, map[string]any{
		"concepts": concepts,
	})
}

func (s *HostServer) handleProposeDecision(ctx context.Context, req Request) Response {
	if s.backend.Sink == nil {
		return errorResponse(req.ID, CodeInternalError, "proposal sink unavailable", nil)
	}
	var params struct {
		Proposer          string                `json:"proposer"`
		Decision          *ext.ProposedDecision `json:"decision"`
		DecisionID        string                `json:"decision_id"`
		Title             string                `json:"title"`
		BodyText          string                `json:"body_text"`
		RationaleSlot     string                `json:"rationale_slot"`
		SymbolIDs         []string              `json:"symbol_ids"`
		SupersedesChunkID string                `json:"supersedes_chunk_id"`
		SourcePath        string                `json:"source_path"`
		CommitSHA         string                `json:"commit_sha"`
	}
	if err := decodeParams(req.Params, &params); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "invalid parameters", nil)
	}

	dec := params.Decision
	if dec == nil {
		dec = &ext.ProposedDecision{
			DecisionID:        params.DecisionID,
			Title:             params.Title,
			BodyText:          params.BodyText,
			RationaleSlot:     params.RationaleSlot,
			SymbolIDs:         params.SymbolIDs,
			SupersedesChunkID: params.SupersedesChunkID,
			SourcePath:        params.SourcePath,
			CommitSHA:         params.CommitSHA,
		}
	}

	decCopy := *dec
	if dec.SymbolIDs != nil {
		decCopy.SymbolIDs = append([]string(nil), dec.SymbolIDs...)
	}
	principal := s.Principal()
	if label := strings.TrimSpace(params.Proposer); label != "" && label != principal {
		if strings.TrimSpace(decCopy.BodyText) == "" {
			decCopy.BodyText = strings.TrimSpace(decCopy.Title)
		}
		if decCopy.BodyText != "" {
			decCopy.BodyText += "\n\n[proposer_label: " + label + "]"
		} else {
			decCopy.BodyText = "[proposer_label: " + label + "]"
		}
	}

	receipt, err := s.backend.Sink.Submit(ctx, principal, ext.KnowledgeProposal{
		ProposalType:      "decision",
		Decision:          &decCopy,
		ActiveInRetrieval: false,
	})
	if err != nil {
		pub := redact.SanitizeError(MethodHostProposeDecision, err)
		return errorResponse(req.ID, proposalErrorCode(err), pub.Error(), sanitizeReceipt(receipt))
	}
	return resultResponse(req.ID, receipt)
}

func (s *HostServer) handleProposeAssertion(ctx context.Context, req Request) Response {
	if s.backend.Sink == nil {
		return errorResponse(req.ID, CodeInternalError, "proposal sink unavailable", nil)
	}
	var params struct {
		Proposer    string                 `json:"proposer"`
		Assertion   *ext.ProposedAssertion `json:"assertion"`
		AssertionID string                 `json:"assertion_id"`
		ConceptID   string                 `json:"concept_id"`
		SymbolID    string                 `json:"symbol_id"`
		Predicate   string                 `json:"predicate"`
		Confidence  float64                `json:"confidence"`
		Evidence    string                 `json:"evidence"`
	}
	if err := decodeParams(req.Params, &params); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "invalid parameters", nil)
	}

	assertion := params.Assertion
	if assertion == nil {
		assertion = &ext.ProposedAssertion{
			AssertionID: params.AssertionID,
			ConceptID:   params.ConceptID,
			SymbolID:    params.SymbolID,
			Predicate:   params.Predicate,
			Confidence:  params.Confidence,
			Evidence:    params.Evidence,
		}
	}

	assertionCopy := *assertion
	principal := s.Principal()
	if label := strings.TrimSpace(params.Proposer); label != "" && label != principal {
		if strings.TrimSpace(assertionCopy.Evidence) != "" {
			assertionCopy.Evidence += "\n\n[proposer_label: " + label + "]"
		} else {
			assertionCopy.Evidence = "[proposer_label: " + label + "]"
		}
	}

	receipt, err := s.backend.Sink.Submit(ctx, principal, ext.KnowledgeProposal{
		ProposalType:      "assertion",
		Assertion:         &assertionCopy,
		ActiveInRetrieval: false,
	})
	if err != nil {
		pub := redact.SanitizeError(MethodHostProposeAssertion, err)
		return errorResponse(req.ID, proposalErrorCode(err), pub.Error(), sanitizeReceipt(receipt))
	}
	return resultResponse(req.ID, receipt)
}

func proposalErrorCode(err error) int {
	switch {
	case errors.Is(err, ext.ErrProposalQuarantined):
		return CodeProposalQuarantined
	case errors.Is(err, ext.ErrProposalRejected):
		return CodeProposalRejected
	default:
		return CodeInternalError
	}
}

func sanitizeReceipt(r ext.ProposalReceipt) ext.ProposalReceipt {
	r.ActiveInRetrieval = false
	if len(r.Warnings) > 0 {
		clean := make([]string, len(r.Warnings))
		for i, w := range r.Warnings {
			clean[i] = redact.RedactText(w)
		}
		r.Warnings = clean
	}
	return r
}

func decodeParams(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("params required")
	}
	return json.Unmarshal(trimmed, dst)
}

func clampLimit(limit, defVal, maxVal int) int {
	if limit <= 0 {
		return defVal
	}
	if limit > maxVal {
		return maxVal
	}
	return limit
}

func resultResponse(id json.RawMessage, result any) Response {
	data, err := json.Marshal(result)
	if err != nil {
		return errorResponse(id, CodeInternalError, "marshal response failed", nil)
	}
	return Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  data,
	}
}

func errorResponse(id json.RawMessage, code int, msg string, data any) Response {
	return Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: redact.RedactText(msg),
			Data:    data,
		},
	}
}
