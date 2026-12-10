// Package memory implements a pure-Go, thread-safe, zero-CGO in-memory storage
// backend implementing spi.GraphStore, spi.VectorStore, and spi.GovernanceStore
// with semantic parity to pkg/store/sqlite.
package memory

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// ErrViewGenNotFound is returned when PublishViewGen or GetViewGen targets a
// non-existent view_gen.
var ErrViewGenNotFound = errors.New("memory: view_generation not found")

// Compile-time port contract assertions.
var (
	_ spi.GraphStore      = (*Store)(nil)
	_ spi.VectorStore     = (*Store)(nil)
	_ spi.GovernanceStore = (*Store)(nil)
	_ spi.OntologyStore   = (*Store)(nil)
	_ spi.GraphStore      = (*graphPort)(nil)
	_ spi.VectorStore     = (*vectorPort)(nil)
	_ spi.GovernanceStore = (*governancePort)(nil)
	_ spi.OntologyStore   = (*ontologyPort)(nil)
)

type fileKey struct {
	viewGen int64
	fileID  int64
}

type filePathKey struct {
	viewGen  int64
	filePath string
}

type fileDepKey struct {
	viewGen   int64
	srcFileID int64
	depFileID int64
}

type trigramKey struct {
	viewGen int64
	layer   int
	trigram [3]byte
}

type symIDKey struct {
	viewGen  int64
	symbolID string
}

type edgeKey struct {
	viewGen      int64
	srcPK        int64
	dstPK        int64
	kindID       model.EdgeKindID
	line         int
	dispatchKind string
}

type stmtFactKey struct {
	ownerPK int64
	stmtOrd int
}

type unresolvedKey struct {
	viewGen       int64
	srcPK         int64
	line          int
	writtenTarget string
}

type reachKey struct {
	viewGen  int64
	targetPK int64
}

type symChangeKey struct {
	symbolID string
	crID     string
}

type chunkLinkKey struct {
	chunkID  string
	symbolID string
	role     string
}

// Store is a thread-safe, pure-Go in-memory implementation of GraphStore,
// VectorStore, and GovernanceStore.
type Store struct {
	mu sync.RWMutex

	nextViewGen  int64
	viewGens     map[int64]model.ViewGeneration
	buildConfigs map[int]model.BuildConfig

	fileBlobs       map[fileKey]model.FileBlob
	fileBlobsByPath map[filePathKey]int64
	fileDeps        map[fileDepKey]model.FileDep
	fileTrigrams    map[trigramKey][]byte

	symbols      map[int64]model.Symbol
	symbolPKByID map[symIDKey]int64
	symbolFTS    map[int64]*symbolFTSIndex

	edges          map[edgeKey]model.Edge
	stmtFacts      map[stmtFactKey]model.StmtFact
	unresolvedRefs map[unresolvedKey]model.UnresolvedRef
	reachEntries   map[reachKey]model.ReachEntry

	changeRequests map[string]model.ChangeRequest
	symbolChanges  map[symChangeKey]model.SymbolChange

	nextFindingID  int64
	safetyFindings map[int64]model.SafetyFinding

	manifest map[string]string

	vectorChunks   map[string]model.VectorChunk
	vectorFTS      *vectorFTSIndex
	vectorFTSDirty bool
	chunkLinks     map[chunkLinkKey]model.ChunkSymbolLink

	pendingDecisions map[string]spi.GovernanceProposal
	auditLog         []spi.GovernanceAuditEntry

	ontConcepts      map[string]spi.OntologyConcept
	ontTerms         map[string]spi.OntologyTerm
	ontRequirements  map[string]spi.OntologyRequirement
	ontEvidenceSpans map[string]spi.OntologyEvidenceSpan
	ontAssertions    map[string]spi.OntologyAssertion
}

// New constructs a new empty in-memory Store.
func New() *Store {
	return &Store{
		viewGens:         make(map[int64]model.ViewGeneration),
		buildConfigs:     make(map[int]model.BuildConfig),
		fileBlobs:        make(map[fileKey]model.FileBlob),
		fileBlobsByPath:  make(map[filePathKey]int64),
		fileDeps:         make(map[fileDepKey]model.FileDep),
		fileTrigrams:     make(map[trigramKey][]byte),
		symbols:          make(map[int64]model.Symbol),
		symbolPKByID:     make(map[symIDKey]int64),
		symbolFTS:        make(map[int64]*symbolFTSIndex),
		edges:            make(map[edgeKey]model.Edge),
		stmtFacts:        make(map[stmtFactKey]model.StmtFact),
		unresolvedRefs:   make(map[unresolvedKey]model.UnresolvedRef),
		reachEntries:     make(map[reachKey]model.ReachEntry),
		changeRequests:   make(map[string]model.ChangeRequest),
		symbolChanges:    make(map[symChangeKey]model.SymbolChange),
		safetyFindings:   make(map[int64]model.SafetyFinding),
		manifest:         make(map[string]string),
		vectorChunks:     make(map[string]model.VectorChunk),
		vectorFTSDirty:   true,
		chunkLinks:       make(map[chunkLinkKey]model.ChunkSymbolLink),
		pendingDecisions: make(map[string]spi.GovernanceProposal),
		ontConcepts:      make(map[string]spi.OntologyConcept),
		ontTerms:         make(map[string]spi.OntologyTerm),
		ontRequirements:  make(map[string]spi.OntologyRequirement),
		ontEvidenceSpans: make(map[string]spi.OntologyEvidenceSpan),
		ontAssertions:    make(map[string]spi.OntologyAssertion),
	}
}

// Close satisfies GraphStore, VectorStore, GovernanceStore, and OntologyStore.
func (s *Store) Close() error { return nil }

// Graph returns a narrow spi.GraphStore view over s.
func (s *Store) Graph() spi.GraphStore { return &graphPort{Store: s} }

// Vector returns a narrow spi.VectorStore view over s.
func (s *Store) Vector() spi.VectorStore { return &vectorPort{Store: s} }

// Governance returns a narrow spi.GovernanceStore view over s.
func (s *Store) Governance() spi.GovernanceStore { return &governancePort{Store: s} }

// Ontology returns a narrow spi.OntologyStore view over s.
func (s *Store) Ontology() spi.OntologyStore { return &ontologyPort{Store: s} }

type graphPort struct{ *Store }

func (p *graphPort) Close() error { return nil }

type vectorPort struct{ *Store }

func (p *vectorPort) Close() error { return nil }

type governancePort struct{ *Store }

func (p *governancePort) Close() error { return nil }

type ontologyPort struct{ *Store }

func (p *ontologyPort) Close() error { return nil }

// ActiveViewGen returns the currently published ('active') view_gen, or 0 if none.
func (s *Store) ActiveViewGen() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var best int64
	for id, vg := range s.viewGens {
		if vg.State == "active" && id > best {
			best = id
		}
	}
	return best, nil
}

// BeginViewGen creates a new view_generation in 'building' state.
func (s *Store) BeginViewGen(parentGen int64, commitSHA string, incremental bool) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextViewGen++
	id := s.nextViewGen
	var parentPtr *int64
	if parentGen > 0 {
		p := parentGen
		parentPtr = &p
	}
	s.viewGens[id] = model.ViewGeneration{
		ViewGen:       id,
		ParentGen:     parentPtr,
		CommitSHA:     commitSHA,
		State:         "building",
		IsIncremental: incremental,
		CreatedAt:     time.Now().UTC().Unix(),
	}
	return id, nil
}

// PublishViewGen atomically retires any previously active generation and marks viewGen active.
func (s *Store) PublishViewGen(viewGen int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	target, ok := s.viewGens[viewGen]
	if !ok {
		return fmt.Errorf("%w: %d", ErrViewGenNotFound, viewGen)
	}
	for id, vg := range s.viewGens {
		if vg.State == "active" && id != viewGen {
			vg.State = "retired"
			s.viewGens[id] = vg
		}
	}
	target.State = "active"
	s.viewGens[viewGen] = target
	return nil
}

// GetViewGen returns metadata for a single view_generation.
func (s *Store) GetViewGen(viewGen int64) (model.ViewGeneration, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	vg, ok := s.viewGens[viewGen]
	if !ok {
		return model.ViewGeneration{}, fmt.Errorf("%w: %d", ErrViewGenNotFound, viewGen)
	}
	if vg.ParentGen != nil {
		p := *vg.ParentGen
		vg.ParentGen = &p
	}
	return vg, nil
}

// InsertBuildConfig inserts or updates a build_configs entry.
func (s *Store) InsertBuildConfig(cfg model.BuildConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.buildConfigs[cfg.ConfigBit] = cfg
	return nil
}

// SetManifest replaces all manifest key/value pairs.
func (s *Store) SetManifest(kv map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.manifest = make(map[string]string, len(kv))
	for k, v := range kv {
		s.manifest[k] = v
	}
	return nil
}

// SetManifestKey upserts a single manifest key/value pair.
func (s *Store) SetManifestKey(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.manifest[key] = value
	return nil
}

// GetManifest returns a copy of all manifest key/value pairs.
func (s *Store) GetManifest() (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]string, len(s.manifest))
	for k, v := range s.manifest {
		out[k] = v
	}
	return out, nil
}

// GetManifestKey fetches a single manifest value by key.
func (s *Store) GetManifestKey(key string) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	v, ok := s.manifest[key]
	return v, ok, nil
}

// Stats returns row counts for viewGen and global tables.
func (s *Store) Stats(viewGen int64) (spi.StoreStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	st := spi.StoreStats{
		ViewGen:          viewGen,
		SymbolsByLayer:   make(map[model.Layer]int),
		ChangeRequests:   len(s.changeRequests),
		SymbolChanges:    len(s.symbolChanges),
		VectorChunks:     len(s.vectorChunks),
		ChunkSymbolLinks: len(s.chunkLinks),
	}
	for k := range s.fileBlobs {
		if k.viewGen == viewGen {
			st.FileBlobs++
		}
	}
	for k := range s.fileDeps {
		if k.viewGen == viewGen {
			st.FileDeps++
		}
	}
	for k := range s.fileTrigrams {
		if k.viewGen == viewGen {
			st.FileTrigrams++
		}
	}
	for _, sym := range s.symbols {
		if sym.ViewGen == viewGen {
			st.Symbols++
			st.SymbolsByLayer[sym.Layer]++
		}
	}
	for k := range s.edges {
		if k.viewGen == viewGen {
			st.Edges++
		}
	}
	for k := range s.unresolvedRefs {
		if k.viewGen == viewGen {
			st.UnresolvedRefs++
		}
	}
	for k := range s.reachEntries {
		if k.viewGen == viewGen {
			st.ReachEntries++
		}
	}
	for _, f := range s.safetyFindings {
		if f.ViewGen == viewGen {
			st.SafetyFindings++
		}
	}
	for k := range s.stmtFacts {
		if sym, ok := s.symbols[k.ownerPK]; ok && sym.ViewGen == viewGen {
			st.StmtFacts++
		}
	}
	return st, nil
}
