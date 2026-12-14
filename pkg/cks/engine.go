package cks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/0xmhha/knowledge-system/pkg/ext"
	frontendall "github.com/0xmhha/knowledge-system/pkg/frontend/all"
	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/ontology"
	scopeall "github.com/0xmhha/knowledge-system/pkg/scope/all"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

// Config configures an Engine opened via Open.
type Config struct {
	Mode            EngineMode
	DBPath          string
	ReadOnly        bool
	GraphStore      spi.GraphStore
	VectorStore     spi.VectorStore
	GovernanceStore spi.GovernanceStore
	OntologyStore   spi.OntologyStore
	OntologyPack    string
	// TrustOntologyPack allows OntologyPack loaded during Open to preserve
	// self-declared status: verified entries. When false (the safe default),
	// verified statuses in OntologyPack are downgraded to proposed.
	TrustOntologyPack bool
	// OntologyExpansion selects whether Locate re-ranks results with verified
	// ontology anchors. The zero value (OntologyExpansionAuto) enables it.
	OntologyExpansion OntologyExpansion
	Registry          *spi.Registry
	ScopePolicies     []spi.ScopePolicy
	Embedder          spi.Embedder
	EmbedderBackend   string // "auto" | "hash" | "ollama"
	OllamaEndpoint    string
	OllamaModel       string
	EmbedDim          int
	Chunker           spi.Chunker
	Sanitizer         *sanitizer.Sanitizer
	Reranker          spi.Reranker
	Extensions        []ext.Extension
}

// Engine is the Pure-Go L3 unified knowledge engine facade coordinating
// Graph-DB, Vector-DB, and Governance stores under a single EngineMode.
type Engine struct {
	mode          EngineMode
	caps          Capabilities
	readOnly      bool
	ownedSQLStore *sqlite.Store
	graphStore    spi.GraphStore
	vectorStore   spi.VectorStore
	govStore      spi.GovernanceStore
	ontologyStore spi.OntologyStore
	// ontologyMu serializes resolver creation, domain-data probes, and
	// invalidation. ontologyRes and ontologyGate are read lock-free by Locate.
	ontologyMu        sync.Mutex
	ontologyRes       atomic.Pointer[ontology.Resolver]
	ontologyGate      atomic.Uint32
	ontologyExpansion OntologyExpansion
	registry          *spi.Registry
	policies          []spi.ScopePolicy
	embedder          spi.Embedder
	sanitizer         *sanitizer.Sanitizer
	chunker           spi.Chunker
	reranker          spi.Reranker
	extensions        []ext.Extension
	graphBuilder      *graph.Builder
	graphQuerier      *graph.Querier
	vectorBuilder     *vector.Builder

	closeOnce sync.Once
	closeErr  error
}

// Open validates cfg, opens or binds storage adapters, initializes only the
// subsystems permitted by Mode, and returns a ready Engine.
func Open(ctx context.Context, cfg Config) (*Engine, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	mode, err := ParseMode(string(cfg.Mode))
	if err != nil {
		return nil, err
	}
	caps := mode.Capabilities()
	ontExpansion, err := parseOntologyExpansion(cfg.OntologyExpansion)
	if err != nil {
		return nil, err
	}

	e := &Engine{
		mode:              mode,
		caps:              caps,
		readOnly:          cfg.ReadOnly,
		graphStore:        cfg.GraphStore,
		vectorStore:       cfg.VectorStore,
		govStore:          cfg.GovernanceStore,
		ontologyStore:     cfg.OntologyStore,
		ontologyExpansion: ontExpansion,
		policies:          append([]spi.ScopePolicy(nil), cfg.ScopePolicies...),
		sanitizer:         cfg.Sanitizer,
		chunker:           cfg.Chunker,
		reranker:          cfg.Reranker,
	}
	if len(cfg.Extensions) > 0 {
		exts := make([]ext.Extension, 0, len(cfg.Extensions))
		for _, ex := range cfg.Extensions {
			if ex == nil {
				continue
			}
			if err := ex.Manifest().Validate(); err != nil {
				return nil, fmt.Errorf("cks.Open: invalid extension manifest: %w", err)
			}
			exts = append(exts, ex)
		}
		e.extensions = exts
	}
	if e.sanitizer == nil {
		e.sanitizer = sanitizer.Default()
	}

	if err := e.initStores(cfg); err != nil {
		return nil, err
	}

	cleanupOnErr := func(cause error) (*Engine, error) {
		_ = e.Close()
		return nil, cause
	}

	if strings.TrimSpace(cfg.OntologyPack) != "" && !cfg.ReadOnly {
		if _, err := e.LoadOntologyPackWithOptions(ctx, cfg.OntologyPack, ontology.PackLoadOptions{
			TrustPack: cfg.TrustOntologyPack,
		}); err != nil {
			return cleanupOnErr(fmt.Errorf("cks.Open: load ontology pack: %w", err))
		}
	}

	e.registry = cfg.Registry
	if e.registry == nil {
		reg, err := defaultRegistry()
		if err != nil {
			return cleanupOnErr(fmt.Errorf("cks.Open: init default registry: %w", err))
		}
		e.registry = reg
	}

	if caps.GraphEnabled {
		gbOpts := make([]graph.Option, 0, 2+len(e.policies))
		gbOpts = append(gbOpts, graph.WithStore(e.graphStore), graph.WithRegistry(e.registry))
		for _, p := range e.policies {
			if p != nil {
				gbOpts = append(gbOpts, graph.WithScopePolicy(p))
			}
		}
		gb, err := graph.NewBuilder(gbOpts...)
		if err != nil {
			return cleanupOnErr(fmt.Errorf("cks.Open: init graph builder: %w", err))
		}
		e.graphBuilder = gb
		e.graphQuerier = graph.NewQuerier(e.graphStore)
	}

	// Strict mode isolation: never initialize an embedder or vector.Builder in ModeGraphOnly.
	if caps.VectorEnabled {
		emb, err := resolveEmbedder(cfg)
		if err != nil {
			return cleanupOnErr(err)
		}
		e.embedder = emb
		if e.chunker == nil {
			e.chunker = vector.NewDefaultGraphChunker()
		}
		vbOpts := []vector.Option{
			vector.WithVectorStore(e.vectorStore),
			vector.WithEmbedder(e.embedder),
			vector.WithChunker(e.chunker),
			vector.WithSanitizer(e.sanitizer),
		}
		if e.graphStore != nil {
			vbOpts = append(vbOpts, vector.WithGraphReader(e.graphStore))
		}
		if e.reranker != nil {
			vbOpts = append(vbOpts, vector.WithReranker(e.reranker))
		}
		vb, err := vector.NewBuilder(vbOpts...)
		if err != nil {
			return cleanupOnErr(fmt.Errorf("cks.Open: init vector builder: %w", err))
		}
		e.vectorBuilder = vb
	}

	return e, nil
}

func (e *Engine) initStores(cfg Config) error {
	needSQL := e.needsSQLiteStore(cfg)
	if needSQL {
		if strings.TrimSpace(cfg.DBPath) == "" {
			return errors.New("cks.Open: DBPath is required when required custom stores are not supplied")
		}
		var (
			sqlStore *sqlite.Store
			err      error
		)
		if cfg.ReadOnly {
			sqlStore, err = sqlite.OpenReadOnly(cfg.DBPath)
		} else {
			sqlStore, err = sqlite.Open(cfg.DBPath)
			if err == nil {
				if mErr := sqlStore.Migrate(); mErr != nil {
					_ = sqlStore.Close()
					return fmt.Errorf("cks.Open: migrate sqlite store: %w", mErr)
				}
			}
		}
		if err != nil {
			return fmt.Errorf("cks.Open: open sqlite store: %w", err)
		}
		e.ownedSQLStore = sqlStore
		if e.graphStore == nil && (e.caps.GraphEnabled || e.mode == ModeVectorOnly) {
			e.graphStore = sqlStore.Graph()
		}
		if e.vectorStore == nil && e.caps.VectorEnabled {
			e.vectorStore = sqlStore.Vector()
		}
		if e.govStore == nil {
			e.govStore = sqlStore.Governance()
		}
		if e.ontologyStore == nil {
			e.ontologyStore = sqlStore.Ontology()
		}
	}

	if e.caps.GraphEnabled && e.graphStore == nil {
		_ = e.Close()
		return fmt.Errorf("cks.Open: GraphStore is required in mode %s", e.mode)
	}
	if e.caps.VectorEnabled && e.vectorStore == nil {
		_ = e.Close()
		return fmt.Errorf("cks.Open: VectorStore is required in mode %s", e.mode)
	}
	return nil
}

func (e *Engine) needsSQLiteStore(cfg Config) bool {
	if e.caps.GraphEnabled && e.graphStore == nil {
		return true
	}
	if e.caps.VectorEnabled && e.vectorStore == nil {
		return true
	}
	if strings.TrimSpace(cfg.DBPath) != "" && e.ontologyStore == nil && strings.TrimSpace(cfg.OntologyPack) != "" {
		return true
	}
	if strings.TrimSpace(cfg.DBPath) != "" && e.govStore == nil &&
		e.graphStore == nil && e.vectorStore == nil {
		return true
	}
	return false
}

func defaultRegistry() (*spi.Registry, error) {
	reg := spi.NewRegistry()
	scopeall.RegisterAll(reg)
	if _, err := frontendall.RegisterAll(reg, frontendall.Options{}); err != nil {
		_ = reg.Close()
		return nil, err
	}
	return reg, nil
}

func resolveEmbedder(cfg Config) (spi.Embedder, error) {
	if cfg.Embedder != nil {
		return cfg.Embedder, nil
	}
	backend := strings.ToLower(strings.TrimSpace(cfg.EmbedderBackend))
	switch backend {
	case "", "auto":
		if strings.TrimSpace(cfg.OllamaModel) != "" {
			return buildOllamaEmbedder(cfg), nil
		}
		dim := cfg.EmbedDim
		if dim <= 0 {
			dim = vector.DefaultDims
		}
		return vector.NewLocalHashEmbedder(dim), nil
	case "hash":
		dim := cfg.EmbedDim
		if dim <= 0 {
			dim = vector.DefaultDims
		}
		return vector.NewLocalHashEmbedder(dim), nil
	case "ollama":
		return buildOllamaEmbedder(cfg), nil
	default:
		return nil, fmt.Errorf("cks.Open: unsupported embedder backend %q (supported: auto, hash, ollama)", cfg.EmbedderBackend)
	}
}

func buildOllamaEmbedder(cfg Config) *vector.OllamaEmbedder {
	var opts []vector.OllamaOption
	if ep := strings.TrimSpace(cfg.OllamaEndpoint); ep != "" {
		opts = append(opts, vector.WithEndpoint(ep))
	}
	if m := strings.TrimSpace(cfg.OllamaModel); m != "" {
		opts = append(opts, vector.WithModel(m))
	}
	if cfg.EmbedDim > 0 {
		opts = append(opts, vector.WithDim(cfg.EmbedDim))
	}
	return vector.NewOllamaEmbedder(opts...)
}

// Mode returns the Engine's active EngineMode.
func (e *Engine) Mode() EngineMode {
	if e == nil {
		return ModeHybrid
	}
	return e.mode
}

// Capabilities returns the capability descriptor for the Engine's active mode.
func (e *Engine) Capabilities() Capabilities {
	if e == nil {
		return ModeHybrid.Capabilities()
	}
	return e.caps
}

// GraphStore returns the configured spi.GraphStore (may be nil in ModeVectorOnly).
func (e *Engine) GraphStore() spi.GraphStore {
	if e == nil {
		return nil
	}
	return e.graphStore
}

// VectorStore returns the configured spi.VectorStore (may be nil in ModeGraphOnly).
func (e *Engine) VectorStore() spi.VectorStore {
	if e == nil {
		return nil
	}
	return e.vectorStore
}

// GovernanceStore returns the configured spi.GovernanceStore, if available.
func (e *Engine) GovernanceStore() spi.GovernanceStore {
	if e == nil {
		return nil
	}
	return e.govStore
}

// Close safely closes all configured Extensions, the SPI Registry, and any
// Engine-owned SQLite store. It is idempotent and safe to call multiple times.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		var errs []error
		for _, ex := range e.extensions {
			if ex == nil {
				continue
			}
			if err := ex.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if e.registry != nil {
			if err := e.registry.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if e.ownedSQLStore != nil {
			if err := e.ownedSQLStore.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		e.closeErr = errors.Join(errs...)
	})
	return e.closeErr
}
