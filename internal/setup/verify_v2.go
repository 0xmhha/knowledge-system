package setup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// V2DBFilename is the unified SQLite v2.0 database file produced by
	// `ckg build --v2` and `cks reindex --v2`.
	V2DBFilename = "graph_v2.db"
	// V2ManifestFilename is the machine-readable manifest stamped alongside
	// graph_v2.db by setup verification and consumed by blue-green promotion,
	// ks-setup profiling, and knowledge-manager diagnostics.
	V2ManifestFilename = "v2-manifest.json"
	// DefaultV2OllamaModel is the default Ollama embedding model for CKS v2.
	DefaultV2OllamaModel = "qwen3-embedding:0.6b"
	// DefaultV2HashDim is the default deterministic local-hash embedding dim.
	DefaultV2HashDim = 256
)

// V2Manifest summarizes a built CKS v2 single-DB dataset (<out>/graph_v2.db)
// and pins its source/embedding coordinates for blue-green promotion gates.
type V2Manifest struct {
	SchemaVersion       string          `json:"schema_version"`
	Engine              string          `json:"engine"`
	DBFile              string          `json:"db_file"`
	DBSHA256            string          `json:"db_sha256,omitempty"`
	ProjectID           string          `json:"project_id,omitempty"`
	SnapshotID          string          `json:"snapshot_id,omitempty"`
	DatasetID           string          `json:"dataset_id,omitempty"`
	FileManifestDigest  string          `json:"file_manifest_digest,omitempty"`
	CapturePolicyDigest string          `json:"capture_policy_digest,omitempty"`
	SourceMode          string          `json:"source_mode,omitempty"`
	SrcRoot             string          `json:"src_root,omitempty"`
	SrcCommit           string          `json:"src_commit,omitempty"`
	ViewGen             int64           `json:"view_gen"`
	Files               int             `json:"files"`
	Symbols             int             `json:"symbols"`
	Edges               int             `json:"edges"`
	VectorChunks        int             `json:"vector_chunks"`
	ChunkSymbolLinks    int             `json:"chunk_symbol_links"`
	ChangeRequests      int             `json:"change_requests"`
	SafetyFindings      int             `json:"safety_findings"`
	WithKnowledge       bool            `json:"with_knowledge"`
	Embedder            string          `json:"embedder,omitempty"`
	EmbedModel          string          `json:"embed_model,omitempty"`
	EmbedDim            int             `json:"embed_dim,omitempty"`
	EmbeddingIdentity   json.RawMessage `json:"embedding_identity,omitempty"`
	BuiltAt             string          `json:"built_at"`
}

// EngineV2 is the unified single-DB engine (<out>/graph_v2.db). It is the
// only engine setup builds, and the one an empty selector selects.
const EngineV2 = "v2"

// removedEngineV1 is the separate graph/ + vector/ engine. Its CLI commands
// no longer exist, so selecting it must fail instead of falling back to v2.
const removedEngineV1 = "v1"

// ErrEngineRemoved reports an explicit request for the removed v1 engine.
var ErrEngineRemoved = errors.New("engine_removed: setup engine v1 (separate graph/ and vector/ indexes) was removed; " +
	"use engine v2, the default, by dropping the engine setting or setting it to v2")

// NormalizeEngine validates and normalizes the setup engine selector. Empty
// selects v2. An explicit v1 returns ErrEngineRemoved rather than being mapped
// to v2, so a config written for the old layout is noticed at load time.
func NormalizeEngine(engine string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", EngineV2:
		return EngineV2, nil
	case removedEngineV1:
		return "", ErrEngineRemoved
	default:
		return "", fmt.Errorf("setup: invalid engine %q (supported: %s)", engine, EngineV2)
	}
}

// NormalizeV2Embedder normalizes the embedding backend selector for CKS v2.
// Empty defaults to "ollama"; "mock" aliases "hash" so configs that name the
// offline test backend keep building.
func NormalizeV2Embedder(embedder string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(embedder)) {
	case "", "ollama":
		return "ollama", nil
	case "hash", "local-hash", "mock":
		return "hash", nil
	default:
		return "", fmt.Errorf("setup: unsupported v2 embedder %q (supported: ollama, hash, mock)", embedder)
	}
}

// IsV2VersionDir reports whether dir holds a CKS v2 single-DB dataset
// (v2-manifest.json or graph_v2.db without a v1 graph/manifest.json).
func IsV2VersionDir(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "graph", "manifest.json")); err == nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, V2ManifestFilename)); err == nil {
		return true
	}
	if info, err := os.Stat(filepath.Join(dir, V2DBFilename)); err == nil && !info.IsDir() {
		return true
	}
	return false
}

// ResolveV2EmbeddingIdentity resolves a canonical embedding identity JSON for
// CKS v2 builds without invoking the legacy v1 ckv binary.
func ResolveV2EmbeddingIdentity(ctx context.Context, o Options) (json.RawMessage, error) {
	backend, err := NormalizeV2Embedder(o.Embedder)
	if err != nil {
		return nil, err
	}
	switch backend {
	case "hash":
		dim := o.EmbedDim
		if dim <= 0 {
			dim = DefaultV2HashDim
		}
		raw, err := json.Marshal(struct {
			Dim      int    `json:"dim"`
			Engine   string `json:"engine"`
			Model    string `json:"model"`
			Provider string `json:"provider"`
		}{
			Dim:      dim,
			Engine:   "v2",
			Model:    fmt.Sprintf("local-hash-%d", dim),
			Provider: "hash",
		})
		return raw, err
	case "ollama":
		model := strings.TrimSpace(o.ModelName)
		if model == "" {
			model = DefaultV2OllamaModel
		}
		selectedName, selectedDigest, err := lookupOllamaModelDigest(ctx, o.OllamaURL, model)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(struct {
			Dim         int    `json:"dim"`
			Engine      string `json:"engine"`
			Model       string `json:"model"`
			ModelDigest string `json:"model_digest"`
			Provider    string `json:"provider"`
		}{
			Dim:         o.EmbedDim,
			Engine:      "v2",
			Model:       selectedName,
			ModelDigest: selectedDigest,
			Provider:    "ollama",
		})
		return raw, err
	default:
		return nil, fmt.Errorf("setup: unsupported v2 embedder %q", backend)
	}
}

var ollamaDigestPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func lookupOllamaModelDigest(ctx context.Context, endpoint, model string) (string, string, error) {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if base == "" {
		base = "http://localhost:11434"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/tags", nil)
	if err != nil {
		return "", "", fmt.Errorf("resolve v2 ollama identity: %w", err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("resolve v2 ollama identity: unreachable at %s (%v) — start `ollama serve`", base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("resolve v2 ollama identity: %s/api/tags returned HTTP %d", base, resp.StatusCode)
	}
	var tags struct {
		Models []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return "", "", fmt.Errorf("resolve v2 ollama identity: decode /api/tags: %w", err)
	}
	var names []string
	var selectedName, selectedDigest string
	matches := 0
	for _, m := range tags.Models {
		names = append(names, m.Name)
		if m.Name == model || (!strings.Contains(model, ":") && m.Name == model+":latest") {
			matches++
			selectedName, selectedDigest = m.Name, m.Digest
		}
	}
	if matches > 1 {
		return "", "", fmt.Errorf("resolve v2 ollama identity: model %q is ambiguous; specify an exact tag", model)
	}
	if matches == 0 {
		return "", "", fmt.Errorf("resolve v2 ollama identity: model %q not found at %s (have: %s) — run `ollama pull %s`",
			model, base, strings.Join(names, ", "), model)
	}
	if !ollamaDigestPattern.MatchString(selectedDigest) {
		return "", "", fmt.Errorf("resolve v2 ollama identity: model %q has no valid digest", selectedName)
	}
	return selectedName, selectedDigest, nil
}

// VerifyAndWriteV2Manifest checkpoints and inspects <o.Out>/graph_v2.db,
// asserts active view_gen and knowledge-chunk integrity, and atomically writes
// <o.Out>/v2-manifest.json.
func VerifyAndWriteV2Manifest(ctx context.Context, o Options, emit func(Event)) (V2Manifest, error) {
	if err := ctx.Err(); err != nil {
		return V2Manifest{}, err
	}
	dbPath := o.V2DBPath()
	info, err := os.Stat(dbPath)
	if err != nil {
		return V2Manifest{}, fmt.Errorf("verify-v2: graph_v2.db missing at %s: %w", dbPath, err)
	}
	if info.IsDir() || info.Size() == 0 {
		return V2Manifest{}, fmt.Errorf("verify-v2: graph_v2.db at %s is empty or invalid", dbPath)
	}
	if err := checkpointArtifactContext(ctx, dbPath); err != nil {
		return V2Manifest{}, fmt.Errorf("verify-v2: checkpoint graph_v2.db: %w", err)
	}

	stats, err := inspectV2SQLite(ctx, dbPath)
	if err != nil {
		return V2Manifest{}, fmt.Errorf("verify-v2: %w", err)
	}
	if stats.ViewGen <= 0 {
		return V2Manifest{}, fmt.Errorf("verify-v2: graph_v2.db has no active view_gen")
	}
	withKnowledge := !o.SkipVector
	if withKnowledge && (stats.Files > 0 || stats.Symbols > 0) && stats.VectorChunks == 0 {
		return V2Manifest{}, fmt.Errorf("verify-v2: graph_v2.db has 0 vector chunks with knowledge enabled")
	}

	dbSHA, err := sha256FileContext(ctx, dbPath)
	if err != nil {
		return V2Manifest{}, fmt.Errorf("verify-v2: hash graph_v2.db: %w", err)
	}

	var backend string
	var embIdentity json.RawMessage
	if withKnowledge {
		backend, err = NormalizeV2Embedder(o.Embedder)
		if err != nil {
			return V2Manifest{}, err
		}
		if o.DatasetID != "" || backend == "hash" {
			embIdentity, err = ResolveV2EmbeddingIdentity(ctx, o)
			if err != nil {
				return V2Manifest{}, err
			}
		} else if backend == "ollama" {
			// Best-effort digest capture for unpinned Ollama runs; fail loud if Ollama dropped.
			embIdentity, err = ResolveV2EmbeddingIdentity(ctx, o)
			if err != nil {
				return V2Manifest{}, err
			}
		}
	}

	srcRoot := o.LogicalSrcRoot
	if srcRoot == "" {
		srcRoot = o.Src
	}
	srcCommit := stats.CommitSHA
	if o.SourceMode == "snapshot-only" {
		srcCommit = ""
	}

	embedModel := stats.EmbedModel
	if embedModel == "" && withKnowledge {
		if backend == "hash" {
			dim := o.EmbedDim
			if dim <= 0 {
				dim = DefaultV2HashDim
			}
			embedModel = fmt.Sprintf("local-hash-%d", dim)
		} else if strings.TrimSpace(o.ModelName) != "" {
			embedModel = strings.TrimSpace(o.ModelName)
		} else {
			embedModel = DefaultV2OllamaModel
		}
	}
	embedDim := stats.EmbedDim
	if embedDim == 0 && withKnowledge {
		if o.EmbedDim > 0 {
			embedDim = o.EmbedDim
		} else if backend == "hash" {
			embedDim = DefaultV2HashDim
		}
	}

	m := V2Manifest{
		SchemaVersion:       "2.0",
		Engine:              "v2",
		DBFile:              V2DBFilename,
		DBSHA256:            dbSHA,
		ProjectID:           o.ProjectID,
		SnapshotID:          o.SnapshotID,
		DatasetID:           o.DatasetID,
		FileManifestDigest:  o.FileManifestDigest,
		CapturePolicyDigest: o.CapturePolicyDigest,
		SourceMode:          o.SourceMode,
		SrcRoot:             srcRoot,
		SrcCommit:           srcCommit,
		ViewGen:             stats.ViewGen,
		Files:               stats.Files,
		Symbols:             stats.Symbols,
		Edges:               stats.Edges,
		VectorChunks:        stats.VectorChunks,
		ChunkSymbolLinks:    stats.ChunkSymbolLinks,
		ChangeRequests:      stats.ChangeRequests,
		SafetyFindings:      stats.SafetyFindings,
		WithKnowledge:       withKnowledge,
		Embedder:            backend,
		EmbedModel:          embedModel,
		EmbedDim:            embedDim,
		EmbeddingIdentity:   embIdentity,
		BuiltAt:             time.Now().UTC().Format(time.RFC3339),
	}

	manifestPath := filepath.Join(o.Out, V2ManifestFilename)
	if err := writeJSONAtomic(manifestPath, m); err != nil {
		return V2Manifest{}, fmt.Errorf("verify-v2: write %s: %w", V2ManifestFilename, err)
	}
	if emit != nil {
		emit(Event{
			Time: time.Now().UTC(),
			Step: "verify-v2",
			Type: "output",
			Message: fmt.Sprintf("view_gen=%d files=%d symbols=%d edges=%d vector_chunks=%d links=%d crs=%d embed=%s(%s,%dd)",
				m.ViewGen, m.Files, m.Symbols, m.Edges, m.VectorChunks, m.ChunkSymbolLinks,
				m.ChangeRequests, m.Embedder, m.EmbedModel, m.EmbedDim),
		})
	}
	return m, nil
}

type v2SQLiteStats struct {
	ViewGen          int64
	CommitSHA        string
	Files            int
	Symbols          int
	Edges            int
	VectorChunks     int
	ChunkSymbolLinks int
	ChangeRequests   int
	SafetyFindings   int
	EmbedModel       string
	EmbedDim         int
}

// openV2ReadOnly opens graph_v2.db so that no gate or inspection can write it.
func openV2ReadOnly(dbPath string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: dbPath}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open graph_v2.db: %w", err)
	}
	return db, nil
}

func inspectV2SQLite(ctx context.Context, dbPath string) (v2SQLiteStats, error) {
	db, err := openV2ReadOnly(dbPath)
	if err != nil {
		return v2SQLiteStats{}, err
	}
	defer func() { _ = db.Close() }()

	var s v2SQLiteStats
	if err := db.QueryRowContext(ctx,
		`SELECT view_gen, COALESCE(commit_sha, '') FROM view_generations WHERE state = 'active' ORDER BY view_gen DESC LIMIT 1`,
	).Scan(&s.ViewGen, &s.CommitSHA); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return v2SQLiteStats{}, fmt.Errorf("no active view_generation in graph_v2.db")
		}
		return v2SQLiteStats{}, fmt.Errorf("query view_generations: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_blobs WHERE view_gen = ?`, s.ViewGen).Scan(&s.Files); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count file_blobs: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM symbols WHERE view_gen = ?`, s.ViewGen).Scan(&s.Symbols); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count symbols: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges WHERE view_gen = ?`, s.ViewGen).Scan(&s.Edges); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count edges: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_chunks`).Scan(&s.VectorChunks); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count vector_chunks: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunk_symbol_links`).Scan(&s.ChunkSymbolLinks); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count chunk_symbol_links: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_requests`).Scan(&s.ChangeRequests); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count change_requests: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM safety_findings WHERE view_gen = ?`, s.ViewGen).Scan(&s.SafetyFindings); err != nil {
		return v2SQLiteStats{}, fmt.Errorf("count safety_findings: %w", err)
	}
	if s.VectorChunks > 0 {
		var model string
		var dim int
		err := db.QueryRowContext(ctx,
			`SELECT embed_model, dims FROM vector_chunks WHERE embed_model != '' AND dims > 0 LIMIT 1`,
		).Scan(&model, &dim)
		if err == nil {
			s.EmbedModel = model
			s.EmbedDim = dim
		} else if !errors.Is(err, sql.ErrNoRows) {
			return v2SQLiteStats{}, fmt.Errorf("read vector_chunks embed config: %w", err)
		}
	}
	return s, nil
}

func sha256FileContext(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, contextReader{ctx: ctx, reader: f})
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyV2EngineInputs checks that every repo file indexed in graph_v2.db's
// file_blobs table came verbatim from the retained CapturedSource inventory.
func VerifyV2EngineInputs(versionDir string, captured CapturedSource) error {
	if captured.Identity.SourceMode == "" {
		return fmt.Errorf("v2 engine input reconciliation requires pinned source mode")
	}
	files := make(map[string]string, len(captured.Files))
	for _, f := range captured.Files {
		if f.OriginID == "repo" {
			files[f.Path] = f.SHA256
		}
	}
	dbPath := filepath.Join(versionDir, V2DBFilename)
	u := url.URL{Scheme: "file", Path: dbPath}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("reconcile v2 inputs: open graph_v2.db: %w", err)
	}
	defer func() { _ = db.Close() }()

	var vg int64
	if err := db.QueryRow(`SELECT view_gen FROM view_generations WHERE state = 'active' ORDER BY view_gen DESC LIMIT 1`).Scan(&vg); err != nil {
		return fmt.Errorf("reconcile v2 inputs: active view_gen: %w", err)
	}
	rows, err := db.Query(`SELECT file_path, sha256 FROM file_blobs WHERE view_gen = ? AND layer != 'outside'`, vg)
	if err != nil {
		return fmt.Errorf("reconcile v2 inputs: query file_blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var p, sha string
		if err := rows.Scan(&p, &sha); err != nil {
			return err
		}
		clean := filepath.ToSlash(filepath.Clean(p))
		if clean == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("reconcile v2 input %q has unsafe path", p)
		}
		if sha == "" || files[clean] != sha {
			return fmt.Errorf("reconcile v2 input %q differs from retained source", p)
		}
	}
	return rows.Err()
}

// PublishCandidateIdentityV2 validates v2-manifest.json and atomically stamps
// dataset-identity.json for a pinned CKS v2 candidate version.
func PublishCandidateIdentityV2(versionDir string, source SourceIdentity, inputDigest string) (DatasetIdentity, error) {
	var m V2Manifest
	if err := readJSON(filepath.Join(versionDir, V2ManifestFilename), &m); err != nil {
		return DatasetIdentity{}, fmt.Errorf("read v2 manifest: %w", err)
	}
	if len(m.EmbeddingIdentity) == 0 || !json.Valid(m.EmbeddingIdentity) {
		return DatasetIdentity{}, fmt.Errorf("v2 manifest missing embedding_identity")
	}
	identity, err := NewDatasetIdentity(source, m.EmbeddingIdentity, inputDigest)
	if err != nil {
		return DatasetIdentity{}, err
	}
	if m.SrcCommit != source.SourceCommit {
		return DatasetIdentity{}, fmt.Errorf("v2 commit differs from captured source")
	}
	if m.ProjectID != source.ProjectID || m.SnapshotID != source.SnapshotID ||
		m.DatasetID != identity.DatasetID || m.SourceMode != source.SourceMode ||
		m.FileManifestDigest != source.FileManifestDigest ||
		m.CapturePolicyDigest != source.CapturePolicyDigest {
		return DatasetIdentity{}, fmt.Errorf("v2 native coordinates differ from pre-build identity")
	}
	if err := writeJSONAtomic(filepath.Join(versionDir, "dataset-identity.json"), identity); err != nil {
		return DatasetIdentity{}, err
	}
	return identity, nil
}

func verifyCandidateIdentityV2Context(ctx context.Context, versionDir string, expected SourceIdentity, inputDigest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var identity DatasetIdentity
	if err := readJSON(filepath.Join(versionDir, "dataset-identity.json"), &identity); err != nil {
		return fmt.Errorf("candidate identity: %w", err)
	}
	if identity.Source != expected || identity.InputDigest != inputDigest {
		return fmt.Errorf("candidate project/snapshot/input identity differs from build start")
	}
	if expected.CapturePolicyDigest != "" &&
		(expected.CapturePolicyDigest != capturePolicyDigest(expected.SourceMode) ||
			(expected.FileModePolicy != "" && expected.FileModePolicy != fileModePolicyV1) ||
			expected.SnapshotID != sourceSnapshotID(expected)) {
		return fmt.Errorf("candidate source snapshot or capture policy digest invalid")
	}
	recomputed, err := NewDatasetIdentity(identity.Source, identity.EmbeddingIdentity, identity.InputDigest)
	if err != nil || recomputed.DatasetID != identity.DatasetID {
		return fmt.Errorf("candidate dataset identity digest invalid: %v", err)
	}
	var m V2Manifest
	if err := readJSON(filepath.Join(versionDir, V2ManifestFilename), &m); err != nil {
		return fmt.Errorf("v2 candidate manifest: %w", err)
	}
	if m.Engine != "v2" || m.DBFile != V2DBFilename {
		return fmt.Errorf("snapshot_mismatch: invalid v2 manifest header")
	}
	if m.ProjectID != expected.ProjectID || m.SnapshotID != expected.SnapshotID ||
		m.DatasetID != identity.DatasetID || m.FileManifestDigest != expected.FileManifestDigest ||
		m.CapturePolicyDigest != expected.CapturePolicyDigest || m.SourceMode != expected.SourceMode {
		return fmt.Errorf("snapshot_mismatch: v2 candidate identity differs from dataset")
	}
	fromManifest, err := NewDatasetIdentity(expected, m.EmbeddingIdentity, inputDigest)
	if err != nil || fromManifest.DatasetID != identity.DatasetID {
		return fmt.Errorf("v2 embedding identity differs from candidate dataset: %v", err)
	}
	if m.DBSHA256 != "" {
		actualSHA, err := sha256FileContext(ctx, filepath.Join(versionDir, m.DBFile))
		if err != nil {
			return fmt.Errorf("v2 candidate database unreadable: %w", err)
		}
		if actualSHA != m.DBSHA256 {
			return fmt.Errorf("candidate v2 database differs from pinned bytes")
		}
	}
	if err := VerifyRetainedSourceContext(ctx, versionDir, expected); err != nil {
		return err
	}
	return nil
}

func gateV2(ctx context.Context, dataset, version string, o GateOptions, emit func(Event)) error {
	vdir := filepath.Join(dataset, version)
	var m V2Manifest
	if err := readJSON(filepath.Join(vdir, V2ManifestFilename), &m); err != nil {
		return fmt.Errorf("gate: read v2 manifest: %w", err)
	}
	if m.Engine != "v2" || m.ViewGen <= 0 {
		return fmt.Errorf("gate: v2 manifest has invalid engine/view_gen (%q, %d)", m.Engine, m.ViewGen)
	}
	stats, err := inspectV2SQLite(ctx, filepath.Join(vdir, m.DBFile))
	if err != nil {
		return fmt.Errorf("gate: inspect graph_v2.db: %w", err)
	}
	if stats.ViewGen != m.ViewGen {
		return fmt.Errorf("gate: graph_v2.db active view_gen (%d) differs from manifest (%d)", stats.ViewGen, m.ViewGen)
	}
	if err := checkV2Structure(ctx, filepath.Join(vdir, m.DBFile)); err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	if m.WithKnowledge && stats.VectorChunks <= 0 {
		return fmt.Errorf("gate: v2 database has %d vector chunks — refusing to promote an empty knowledge index", stats.VectorChunks)
	}
	if o.ExpectedSourceSnapshot.SnapshotID != "" {
		if err := verifyCandidateIdentityV2Context(ctx, vdir, o.ExpectedSourceSnapshot, o.ExpectedInputDigest); err != nil {
			return fmt.Errorf("gate: %w", err)
		}
		var candidate DatasetIdentity
		if err := readJSON(filepath.Join(vdir, "dataset-identity.json"), &candidate); err != nil || candidate.DatasetID != o.ExpectedDatasetID {
			return fmt.Errorf("gate: candidate dataset ID differs from pre-build identity: %v", err)
		}
	}
	if len(o.TestCommand) > 0 {
		var testErr error
		if o.ExpectedSourceSnapshot.SnapshotID != "" {
			testErr = runTestGateWithLimits(ctx, vdir, o.Src, o.TestCommand, o.ExternalOrigins, o.CaptureLimits, o.ExpectedSourceSnapshot)
		} else {
			testErr = runTestGate(ctx, vdir, o.Src, o.TestCommand)
		}
		if testErr != nil {
			return fmt.Errorf("gate: test command failed: %w", testErr)
		}
	}
	if o.ExpectedSourceCommit != "" {
		if m.SrcCommit != o.ExpectedSourceCommit {
			return fmt.Errorf("gate: candidate v2 source commit differs from the pre-build commit")
		}
		clean, err := testGateSourceCleanContext(ctx, o.Src, o.ExpectedSourceCommit)
		if err != nil {
			return fmt.Errorf("gate: verify committed source: %w", err)
		}
		if !clean {
			return fmt.Errorf("gate: source changed during build; current left unchanged")
		}
	}
	if o.ExpectedSourceSnapshot.SnapshotID != "" {
		sourceRoot := o.OriginalSrc
		if sourceRoot == "" {
			sourceRoot = o.Src
		}
		current, err := SnapshotSourceIdentityWithLimits(ctx, sourceRoot, o.ExpectedSourceSnapshot.ProjectID,
			o.ExpectedSourceSnapshot.SourceMode, o.ExpectedSourceSnapshot.SourceCommit, o.CaptureLimits, o.ExternalOrigins...)
		if err != nil {
			return fmt.Errorf("gate: verify source snapshot: %w", err)
		}
		if current != o.ExpectedSourceSnapshot {
			return fmt.Errorf("gate: source snapshot changed during build; current left unchanged")
		}
	}
	if emit != nil {
		emit(Event{
			Time: time.Now().UTC(),
			Step: "reindex-gate",
			Type: "output",
			Message: fmt.Sprintf("v2 gate passed: view_gen=%d files=%d symbols=%d edges=%d vector_chunks=%d links=%d",
				stats.ViewGen, stats.Files, stats.Symbols, stats.Edges, stats.VectorChunks, stats.ChunkSymbolLinks),
		})
	}
	return nil
}

// maxStructureFindings bounds how many SQLite findings a failed structural
// gate quotes; the count is always reported in full.
const maxStructureFindings = 3

// checkV2Structure is the structural gate of the single-DB engine. It takes
// the place of the removed `ckg validate`: SQLite's page and index
// consistency check, then the same referential check the store runs after
// its migrations, so an edge or link that points at a missing row fails
// promotion. Both run on a read-only connection.
func checkV2Structure(ctx context.Context, dbPath string) error {
	db, err := openV2ReadOnly(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	quick, err := db.QueryContext(ctx, `PRAGMA quick_check`)
	if err != nil {
		return fmt.Errorf("structural check: quick_check: %w", err)
	}
	var problems []string
	for quick.Next() {
		var line string
		if err := quick.Scan(&line); err != nil {
			_ = quick.Close()
			return fmt.Errorf("structural check: read quick_check: %w", err)
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := errors.Join(quick.Err(), quick.Close()); err != nil {
		return fmt.Errorf("structural check: quick_check: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("structural check: graph_v2.db failed quick_check (%d findings): %s",
			len(problems), strings.Join(problems[:min(len(problems), maxStructureFindings)], "; "))
	}

	fk, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("structural check: foreign_key_check: %w", err)
	}
	var violations []string
	for fk.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := fk.Scan(&table, &rowid, &parent, &fkid); err != nil {
			_ = fk.Close()
			return fmt.Errorf("structural check: read foreign_key_check: %w", err)
		}
		violations = append(violations, table+"->"+parent)
	}
	if err := errors.Join(fk.Err(), fk.Close()); err != nil {
		return fmt.Errorf("structural check: foreign_key_check: %w", err)
	}
	if len(violations) > 0 {
		return fmt.Errorf("structural check: graph_v2.db has %d dangling references: %s",
			len(violations), strings.Join(violations[:min(len(violations), maxStructureFindings)], "; "))
	}
	return nil
}
