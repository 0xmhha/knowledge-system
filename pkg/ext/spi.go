// Package ext defines the stable CKS-EXT-1 Service Provider Interface (SPI)
// separating the Pure-Go core knowledge engine from optional out-of-process
// extensions, LLM knowledge extractors, and domain packs.
package ext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// ProtocolCKSEXT1 identifies version 1 of the CKS extension wire contract.
const ProtocolCKSEXT1 = "CKS-EXT-1"

// Capability enumerates the bounded, least-privilege permissions an extension
// may declare in its manifest. Direct storage mutation and retrieval promotion
// are never grantable to extensions.
type Capability string

const (
	// CapReadGraph grants read-only access to the active symbol/edge graph view.
	CapReadGraph Capability = "read_graph"
	// CapReadVector grants read-only access to vector chunk search.
	CapReadVector Capability = "read_vector"
	// CapReadOntology grants read-only access to ontology concepts and assertions.
	CapReadOntology Capability = "read_ontology"
	// CapProposeOnly restricts mutations to quarantined proposal submission.
	CapProposeOnly Capability = "propose_only"
)

// ExtensionManifest describes an extension's identity, protocol, and requested
// least-privilege capabilities.
type ExtensionManifest struct {
	Name         string       `json:"name"`
	Version      string       `json:"version"`
	Protocol     string       `json:"protocol"`
	Description  string       `json:"description,omitempty"`
	Capabilities []Capability `json:"capabilities"`
}

// Validate checks that the manifest targets CKS-EXT-1 and declares only known
// read-only or propose-only capabilities (fail-closed on unknown or write caps).
func (m ExtensionManifest) Validate() error {
	if strings.TrimSpace(m.Name) == "" {
		return errors.New("ext: manifest name is required")
	}
	if strings.TrimSpace(m.Version) == "" {
		return errors.New("ext: manifest version is required")
	}
	if m.Protocol != ProtocolCKSEXT1 {
		return fmt.Errorf("ext: unsupported protocol %q (want %q)", m.Protocol, ProtocolCKSEXT1)
	}
	if len(m.Capabilities) == 0 {
		return errors.New("ext: manifest must declare at least one capability")
	}
	for _, cap := range m.Capabilities {
		if !isAllowedCapability(cap) {
			return fmt.Errorf("ext: forbidden or unknown capability %q", cap)
		}
	}
	return nil
}

// HasCapability reports whether the manifest declares capability c.
func (m ExtensionManifest) HasCapability(c Capability) bool {
	for _, existing := range m.Capabilities {
		if existing == c {
			return true
		}
	}
	return false
}

func isAllowedCapability(c Capability) bool {
	switch c {
	case CapReadGraph, CapReadVector, CapReadOntology, CapProposeOnly:
		return true
	default:
		return false
	}
}

// Extension is the base lifecycle contract implemented by all CKS extensions.
type Extension interface {
	Manifest() ExtensionManifest
	Close() error
}

// EvidenceBundle packages read-only build artifacts supplied to an
// ImplicitKnowledgeExtractor without granting direct database access.
type EvidenceBundle struct {
	WorkspaceRoot  string            `json:"workspace_root,omitempty"`
	ViewGen        int64             `json:"view_gen"`
	Symbols        []model.Symbol    `json:"symbols,omitempty"`
	Snippets       map[string]string `json:"snippets,omitempty"`
	DocSummaries   []string          `json:"doc_summaries,omitempty"`
	CommitMessages []string          `json:"commit_messages,omitempty"`
}

// ProposedDecision represents a candidate architectural or domain decision
// awaiting sanitization and human governance review.
type ProposedDecision struct {
	DecisionID        string   `json:"decision_id"`
	Title             string   `json:"title"`
	BodyText          string   `json:"body_text"`
	RationaleSlot     string   `json:"rationale_slot,omitempty"`
	SymbolIDs         []string `json:"symbol_ids,omitempty"`
	SupersedesChunkID string   `json:"supersedes_chunk_id,omitempty"`
	SourcePath        string   `json:"source_path,omitempty"`
	CommitSHA         string   `json:"commit_sha,omitempty"`
}

// ProposedConcept represents a candidate ontology concept proposed by an extension.
type ProposedConcept struct {
	ConceptID   string   `json:"concept_id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Description string   `json:"description,omitempty"`
	ParentID    string   `json:"parent_id,omitempty"`
	Terms       []string `json:"terms,omitempty"`
}

// ProposedAssertion represents a candidate concept-to-symbol assertion proposed
// by an extension.
type ProposedAssertion struct {
	AssertionID string  `json:"assertion_id"`
	ConceptID   string  `json:"concept_id"`
	SymbolID    string  `json:"symbol_id"`
	Predicate   string  `json:"predicate"`
	Confidence  float64 `json:"confidence"`
	Evidence    string  `json:"evidence,omitempty"`
}

// KnowledgeProposal wraps a typed extension proposal. ActiveInRetrieval is
// always forced false by QuarantineProposalSink regardless of caller input.
type KnowledgeProposal struct {
	ProposalType      string             `json:"proposal_type"` // "decision" | "concept" | "assertion"
	Decision          *ProposedDecision  `json:"decision,omitempty"`
	Concept           *ProposedConcept   `json:"concept,omitempty"`
	Assertion         *ProposedAssertion `json:"assertion,omitempty"`
	ActiveInRetrieval bool               `json:"active_in_retrieval"`
}

// ProposalReceipt reports the quarantined governance outcome for a submitted proposal.
type ProposalReceipt struct {
	ProposalID        string   `json:"proposal_id"`
	Status            string   `json:"status"` // "pending" | "quarantined_untrusted" | "rejected"
	ActiveInRetrieval bool     `json:"active_in_retrieval"`
	Warnings          []string `json:"warnings,omitempty"`
}

// ProposalSink is the sole write-adjacent boundary exposed to extensions.
type ProposalSink interface {
	Submit(ctx context.Context, proposer string, proposal KnowledgeProposal) (ProposalReceipt, error)
}

// KnowledgeStatus summarizes the active workspace generation and store counts
// exposed through ReadOnlyKnowledgeView.
type KnowledgeStatus struct {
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

// ReadOnlyKnowledgeView exposes strictly read-only retrieval and inspection
// queries to extensions without exposing storage writers or raw DB handles.
type ReadOnlyKnowledgeView interface {
	GetStatus(ctx context.Context) (KnowledgeStatus, error)
	LocateSymbols(ctx context.Context, query string, limit int) ([]spi.SymbolSearchHit, error)
	SearchVector(ctx context.Context, query string, limit int) ([]spi.VectorChunkFTSHit, error)
	ListPending(ctx context.Context, limit int) ([]spi.GovernanceProposal, error)
	ListConcepts(ctx context.Context, kind string, limit int) ([]spi.OntologyConcept, error)
}

// ImplicitKnowledgeExtractor extracts candidate decisions, concepts, and
// assertions from an EvidenceBundle.
type ImplicitKnowledgeExtractor interface {
	Extension
	Extract(ctx context.Context, bundle EvidenceBundle) ([]KnowledgeProposal, error)
}

// PostBuildEnricher inspects a ReadOnlyKnowledgeView after build completion and
// submits candidate proposals to a ProposalSink.
type PostBuildEnricher interface {
	Extension
	Enrich(ctx context.Context, view ReadOnlyKnowledgeView, sink ProposalSink) error
}

// PackProvider supplies serialized ontology or domain pack bytes.
type PackProvider interface {
	Extension
	LoadPackBytes(ctx context.Context) ([]byte, error)
}

// Exporter serializes read-only knowledge artifacts to an output stream.
type Exporter interface {
	Extension
	Export(ctx context.Context, view ReadOnlyKnowledgeView, out io.Writer) error
}
