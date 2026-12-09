package knowledge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

const (
	manifestKeyGitLastHeadSHA    = "git_last_head_sha"
	manifestKeyGitLastMaxCommits = "git_last_max_commits"
)

var deterministicCodeSourceKinds = []string{"code", "invariant", "constraint", "adr", "policy"}

// IncrementalSyncOptions configures incremental knowledge synchronization on top
// of an existing graph_v2.db after merge.Orchestrator.BuildIncremental (or
// cold_fallback).
type IncrementalSyncOptions struct {
	Root            string
	ViewGen         int64
	ChangedFiles    []string
	DeletedFiles    []string
	ChangedContents map[string][]byte // optional pre-read file bytes keyed by repo-relative path
	RefreshAllCode  bool              // true when BuildIncremental fell back to cold_fallback
	MaxGitCommits   int
	SkipCode        bool
	SkipConstraints bool
	SkipDocs        bool
	SkipGit         bool
	EmbedBatchSize  int
}

// IncrementalSyncReport summarizes all incremental knowledge updates, deletions,
// preserved unchanged docs, new Git commits, and drift detections.
type IncrementalSyncReport struct {
	ViewGen             int64
	BootstrappedFull    bool
	CodeChunksUpdated   int
	CodeChunksDeleted   int64
	ConstraintChunks    int
	DocChunksUpdated    int
	DocChunksUnchanged  int
	DocChunksDeleted    int64
	CommitChunksAdded   int
	ChangeRequestsAdded int
	SymbolChangesAdded  int
	LinksWritten        int
	SupersededApplied   int
	DriftReport         DriftReport
}

type storedDocFingerprint struct {
	ChunkID       string
	SourceKind    string
	SourcePath    string
	Title         string
	BodyText      string
	ContextPrefix string
	ValidFrom     int64
	ValidUntil    sql.NullInt64
}

// SyncWorkspaceIncremental incrementally synchronizes code chunks, multilingual
// source constraints, markdown ADRs/policies/incidents/PRs, and new Git history
// commits in-place on store without wiping human_verified decisions,
// pending_decisions, or decision_audit_log.
//
// Unchanged markdown documents are skipped so their original linked_code_hash
// stays intact; subsequent SyncDriftAndZombies marks both unchanged ADRs and
// human-approved decisions linked to modified symbols as drift_status='suspect_drift'.
func SyncWorkspaceIncremental(
	ctx context.Context,
	store *sqlite.Store,
	bridge *vector.Bridge,
	opts IncrementalSyncOptions,
) (*IncrementalSyncReport, error) {
	if store == nil {
		return nil, errors.New("knowledge.SyncWorkspaceIncremental: nil sqlite store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if bridge == nil {
		bridge = vector.NewBridge(store, nil)
	}

	viewGen := opts.ViewGen
	if viewGen <= 0 {
		active, err := store.ActiveViewGen()
		if err != nil {
			return nil, fmt.Errorf("resolve active view_gen: %w", err)
		}
		viewGen = active
	}
	if viewGen <= 0 {
		return nil, errors.New("knowledge.SyncWorkspaceIncremental: no active view_gen")
	}

	// If the database currently has no vector_chunks at all (e.g., upgrading a
	// graph-only graph_v2.db), bootstrap via full IngestWorkspace.
	_, _, existingChunks, err := store.DetectVectorEmbedConfig()
	if err != nil {
		return nil, fmt.Errorf("inspect existing vector_chunks: %w", err)
	}
	if existingChunks == 0 && (!opts.SkipCode || !opts.SkipConstraints || !opts.SkipDocs || !opts.SkipGit) {
		fullRep, err := IngestWorkspace(ctx, store, bridge, IngestOptions{
			Root:            opts.Root,
			ViewGen:         viewGen,
			MaxGitCommits:   opts.MaxGitCommits,
			SkipCode:        opts.SkipCode,
			SkipConstraints: opts.SkipConstraints,
			SkipDocs:        opts.SkipDocs,
			SkipGit:         opts.SkipGit,
			EmbedBatchSize:  opts.EmbedBatchSize,
		})
		if err != nil {
			return nil, err
		}
		return &IncrementalSyncReport{
			ViewGen:             fullRep.ViewGen,
			BootstrappedFull:    true,
			CodeChunksUpdated:   fullRep.CodeChunks,
			ConstraintChunks:    fullRep.ConstraintChunks,
			DocChunksUpdated:    fullRep.DocChunks,
			CommitChunksAdded:   fullRep.CommitChunks,
			ChangeRequestsAdded: fullRep.ChangeRequests,
			SymbolChangesAdded:  fullRep.SymbolChanges,
			LinksWritten:        fullRep.LinksWritten,
			SupersededApplied:   fullRep.SupersededApplied,
			DriftReport:         fullRep.DriftReport,
		}, nil
	}

	report := &IncrementalSyncReport{ViewGen: viewGen}

	changedSet := make(map[string]struct{}, len(opts.ChangedFiles))
	var changedPaths []string
	for _, raw := range opts.ChangedFiles {
		p := normRelPath(raw)
		if p == "" {
			continue
		}
		if _, ok := changedSet[p]; !ok {
			changedSet[p] = struct{}{}
			changedPaths = append(changedPaths, p)
		}
	}

	deletedSet := make(map[string]struct{}, len(opts.DeletedFiles))
	var deletedPaths []string
	for _, raw := range opts.DeletedFiles {
		p := normRelPath(raw)
		if p == "" {
			continue
		}
		if _, ok := deletedSet[p]; !ok {
			deletedSet[p] = struct{}{}
			deletedPaths = append(deletedPaths, p)
		}
	}

	if opts.RefreshAllCode {
		activePaths, err := loadActiveFilePathsForGen(store, viewGen)
		if err != nil {
			return nil, err
		}
		activeSet := make(map[string]struct{}, len(activePaths))
		for _, p := range activePaths {
			activeSet[p] = struct{}{}
			if _, ok := changedSet[p]; !ok {
				changedSet[p] = struct{}{}
				changedPaths = append(changedPaths, p)
			}
		}
		storedPaths, err := loadStoredDeterministicCodePaths(store)
		if err != nil {
			return nil, err
		}
		for _, p := range storedPaths {
			if _, stillActive := activeSet[p]; !stillActive {
				if _, ok := deletedSet[p]; !ok {
					deletedSet[p] = struct{}{}
					deletedPaths = append(deletedPaths, p)
				}
			}
		}
	}
	sort.Strings(changedPaths)
	sort.Strings(deletedPaths)

	normContents := make(map[string][]byte, len(opts.ChangedContents))
	for k, v := range opts.ChangedContents {
		if p := normRelPath(k); p != "" && len(v) > 0 {
			normContents[p] = v
		}
	}

	// 1. Delete deterministic code/constraint chunks for removed source files.
	if !opts.SkipCode || !opts.SkipConstraints {
		for _, p := range deletedPaths {
			n, err := store.DeleteDeterministicVectorChunksByPathAndKinds(p, deterministicCodeSourceKinds)
			if err != nil {
				return nil, fmt.Errorf("delete chunks for removed file %q: %w", p, err)
			}
			report.CodeChunksDeleted += n
		}
	}

	var deltaChunks []model.VectorChunk
	var deltaLinks []model.ChunkSymbolLink
	changedFileBytes := make(map[string][]byte, len(changedPaths))

	// 2. Refresh deterministic code & constraint chunks ONLY for changed/added source files.
	for _, p := range changedPaths {
		fb, ok, err := loadFileBlobForPath(store, viewGen, p)
		if err != nil {
			return nil, err
		}
		content := normContents[p]
		var offsets []uint32
		if len(content) == 0 && ok {
			content = fb.Content
			offsets = fb.LineOffsets
		}
		if len(content) > 0 {
			changedFileBytes[p] = content
			if len(offsets) == 0 {
				offsets = sqlite.ComputeLineOffsets(content)
			}
		}

		if !opts.SkipCode || !opts.SkipConstraints {
			delKinds := make([]string, 0, 3)
			if !opts.SkipCode {
				delKinds = append(delKinds, "code")
			}
			if !opts.SkipConstraints {
				delKinds = append(delKinds, "invariant", "constraint", "adr", "policy")
			}
			n, err := store.DeleteDeterministicVectorChunksByPathAndKinds(p, delKinds)
			if err != nil {
				return nil, fmt.Errorf("delete stale code chunks for %q: %w", p, err)
			}
			report.CodeChunksDeleted += n
		}

		fileSyms, err := loadSymbolsByFilePath(store, viewGen, p)
		if err != nil {
			return nil, err
		}
		if len(fileSyms) == 0 || len(content) == 0 {
			continue
		}

		if !opts.SkipCode {
			for _, s := range fileSyms {
				if s.SymbolID == "" || s.Layer == model.LayerOutside {
					continue
				}
				if s.Kind == "file" || s.Kind == "module" {
					continue
				}
				if s.StartLine <= 0 || s.EndLine < s.StartLine || s.FilePath == "" {
					continue
				}
				body := sqlite.SliceLines(content, offsets, s.StartLine, s.EndLine)
				if strings.TrimSpace(body) == "" {
					body = strings.TrimSpace(s.Signature)
				}
				if body == "" {
					continue
				}
				codeHash := SymbolBodyHash(content, offsets, s)
				if codeHash == "" {
					sum := sha256.Sum256([]byte(body))
					codeHash = hex.EncodeToString(sum[:])
				}
				if len(body) > maxCodeChunkBodyBytes {
					body = truncateUTF8(body, maxCodeChunkBodyBytes)
				}
				title := s.QualifiedName
				if title == "" {
					title = s.Name
				}
				chunkID := "code:" + s.SymbolID
				deltaChunks = append(deltaChunks, model.VectorChunk{
					ChunkID:        chunkID,
					SourceKind:     "code",
					Language:       s.Language,
					Title:          title,
					BodyText:       body,
					ContextPrefix:  formatCodeContextPrefix(p, s.Kind, s.Language, title),
					SourcePath:     p,
					AuthorType:     "deterministic",
					RationaleSlot:  "summary",
					LinkedCodeHash: codeHash,
					DriftStatus:    "fresh",
				})
				deltaLinks = append(deltaLinks, model.ChunkSymbolLink{
					ChunkID:    chunkID,
					SymbolID:   s.SymbolID,
					Role:       "defines",
					Weight:     1.0,
					Provenance: "deterministic",
				})
				report.CodeChunksUpdated++
			}
		}

		if !opts.SkipConstraints {
			cChunks, cLinks := ExtractMultilingualDocConstraints(p, content, fileSyms)
			deltaChunks = append(deltaChunks, cChunks...)
			deltaLinks = append(deltaLinks, cLinks...)
			report.ConstraintChunks += len(cChunks)
		}
	}

	// Load full symbol table lazily only if docs or git ingestion needs it.
	var allSymbols []model.Symbol
	var symbolsLoaded bool
	ensureAllSymbols := func() ([]model.Symbol, error) {
		if symbolsLoaded {
			return allSymbols, nil
		}
		syms, err := loadAllSymbolsForGen(store, viewGen)
		if err != nil {
			return nil, err
		}
		allSymbols = syms
		symbolsLoaded = true
		return allSymbols, nil
	}

	// 3. Incremental Markdown docs (ADRs, policies, incidents, PR notes):
	// only re-embed new or modified docs; delete removed docs; preserve
	// unchanged docs so drift detection catches modified linked code.
	var supersedeEdges []SupersedeEdge
	if !opts.SkipDocs && strings.TrimSpace(opts.Root) != "" {
		storedDocs, err := loadStoredDeterministicDocFingerprints(store)
		if err != nil {
			return nil, err
		}
		parsedDocs := scanMarkdownDocs(opts.Root)

		// Fast path when the code symbol table did not change: verify each
		// markdown file's metadata/body against storedDocs before loading the
		// full symbol table or building the mention index.
		skipDocSymbolResolution := false
		var seenDocIDs map[string]struct{}
		if len(changedPaths) == 0 && len(deletedPaths) == 0 && !opts.RefreshAllCode {
			seenDocIDs = make(map[string]struct{}, len(parsedDocs))
			allBaseUnchanged := true
			for _, d := range parsedDocs {
				seenDocIDs[d.chunkID] = struct{}{}
				fp, exists := storedDocs[d.chunkID]
				if !exists || !docBaseUnchanged(fp, d) {
					allBaseUnchanged = false
					break
				}
			}
			if allBaseUnchanged {
				skipDocSymbolResolution = true
				report.DocChunksUnchanged = len(seenDocIDs)
			}
		}

		if !skipDocSymbolResolution {
			syms, err := ensureAllSymbols()
			if err != nil {
				return nil, err
			}
			docChunks, docLinks, supEdges := buildMarkdownKnowledgeFromParsed(parsedDocs, syms)
			docChunks = deduplicateChunks(docChunks)

			linksByChunk := make(map[string][]model.ChunkSymbolLink)
			for _, l := range docLinks {
				linksByChunk[l.ChunkID] = append(linksByChunk[l.ChunkID], l)
			}

			seenDocIDs = make(map[string]struct{}, len(docChunks))
			updatedDocIDs := make(map[string]struct{})
			var modifiedDocs []model.VectorChunk
			for _, ch := range docChunks {
				seenDocIDs[ch.ChunkID] = struct{}{}
				if fp, exists := storedDocs[ch.ChunkID]; exists && docChunkUnchanged(fp, ch) {
					report.DocChunksUnchanged++
					continue
				}
				modifiedDocs = append(modifiedDocs, ch)
				updatedDocIDs[ch.ChunkID] = struct{}{}
			}

			if len(modifiedDocs) > 0 {
				// Lazily compute symbol body hashes for linked symbols of modified docs.
				symByID := make(map[string]model.Symbol, len(syms))
				for _, s := range syms {
					if s.SymbolID != "" {
						symByID[s.SymbolID] = s
					}
				}
				blobCache := make(map[string]model.FileBlob)
				for i := range modifiedDocs {
					ch := &modifiedDocs[i]
					cLinks := linksByChunk[ch.ChunkID]
					if ch.LinkedCodeHash == "" && len(cLinks) > 0 {
						for _, l := range cLinks {
							if l.SymbolID == "" {
								continue
							}
							if sym, ok := symByID[l.SymbolID]; ok && sym.FilePath != "" {
								rel := normRelPath(sym.FilePath)
								fb, cached := blobCache[rel]
								if !cached {
									if loaded, found, bErr := loadFileBlobForPath(store, viewGen, rel); bErr == nil && found {
										fb = loaded
										blobCache[rel] = fb
									}
								}
								if h := SymbolBodyHash(fb.Content, fb.LineOffsets, sym); h != "" {
									ch.LinkedCodeHash = h
									break
								}
							}
						}
					}
					deltaChunks = append(deltaChunks, *ch)
					deltaLinks = append(deltaLinks, cLinks...)
					report.DocChunksUpdated++
				}
			}

			for _, edge := range supEdges {
				if _, updated := updatedDocIDs[edge.NewChunkID]; updated {
					supersedeEdges = append(supersedeEdges, edge)
				}
			}
		}

		// Delete deterministic markdown chunks whose files were deleted or moved.
		var removedDocIDs []string
		for id := range storedDocs {
			if _, stillPresent := seenDocIDs[id]; !stillPresent {
				removedDocIDs = append(removedDocIDs, id)
			}
		}
		sort.Strings(removedDocIDs)
		for _, id := range removedDocIDs {
			if err := store.DeleteVectorChunk(id); err != nil {
				return nil, fmt.Errorf("delete removed markdown chunk %q: %w", id, err)
			}
			report.DocChunksDeleted++
		}
	}

	// 4. Incremental Git commit history DAG (only new commits, cross-batch parent edges).
	var pendingGitHeadSHA string
	var effectiveMaxGitCommits int
	var shouldPersistGitManifest bool
	if !opts.SkipGit && strings.TrimSpace(opts.Root) != "" {
		effectiveMaxGitCommits = opts.MaxGitCommits
		if effectiveMaxGitCommits <= 0 {
			effectiveMaxGitCommits = defaultMaxGitCommits
		}
		headSHA, existingCRIDs, hasNewCommits, cacheHit, err := hasPendingIncrementalGitCommitsCached(ctx, store, opts.Root, effectiveMaxGitCommits)
		if err != nil {
			return nil, fmt.Errorf("check incremental git commits: %w", err)
		}
		pendingGitHeadSHA = headSHA
		if !cacheHit && headSHA != "" {
			shouldPersistGitManifest = true
		}
		if hasNewCommits {
			syms, err := ensureAllSymbols()
			if err != nil {
				return nil, err
			}
			gitRes, err := IngestIncrementalGitHistory(ctx, opts.Root, syms, effectiveMaxGitCommits, existingCRIDs)
			if err != nil {
				return nil, fmt.Errorf("ingest incremental git history: %w", err)
			}
			if len(gitRes.ChangeRequests) > 0 {
				if err := store.InsertChangeRequests(gitRes.ChangeRequests); err != nil {
					return nil, fmt.Errorf("insert incremental change_requests: %w", err)
				}
				report.ChangeRequestsAdded = len(gitRes.ChangeRequests)
			}
			if len(gitRes.SymbolChanges) > 0 {
				if err := store.InsertSymbolChanges(gitRes.SymbolChanges); err != nil {
					return nil, fmt.Errorf("insert incremental symbol_changes: %w", err)
				}
				report.SymbolChangesAdded = len(gitRes.SymbolChanges)
			}
			deltaChunks = append(deltaChunks, gitRes.Chunks...)
			deltaLinks = append(deltaLinks, gitRes.Links...)
			report.CommitChunksAdded = len(gitRes.Chunks)
		}
	}

	// 5. Embed and persist ONLY delta chunks & links.
	dedupedChunks := deduplicateChunks(deltaChunks)
	dedupedLinks := normalizeAndDedupLinks(deltaLinks)

	if len(dedupedChunks) > 0 {
		batchSize := opts.EmbedBatchSize
		if batchSize <= 0 {
			batchSize = defaultEmbedBatchSize
		}
		if err := embedChunksInBatches(ctx, bridge.Embedder(), dedupedChunks, batchSize); err != nil {
			return nil, err
		}
		if err := store.InsertVectorChunks(dedupedChunks); err != nil {
			return nil, fmt.Errorf("insert incremental vector_chunks: %w", err)
		}
	}
	if len(dedupedLinks) > 0 {
		if err := store.InsertChunkSymbolLinks(dedupedLinks); err != nil {
			return nil, fmt.Errorf("insert incremental chunk_symbol_links: %w", err)
		}
		report.LinksWritten = len(dedupedLinks)
	}

	for _, edge := range supersedeEdges {
		if err := store.SupersedeVectorChunk(edge.OldChunkID, edge.NewChunkID, edge.AtUnix); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("supersede %q -> %q: %w", edge.OldChunkID, edge.NewChunkID, err)
		}
		report.SupersededApplied++
	}

	// 6. Purge dangling links/zombies, mark stale ADRs & approved decisions as
	// suspect_drift for modified symbols, and invalidate the in-memory slab.
	driftRep, err := SyncDriftAndZombies(store, bridge, viewGen, changedFileBytes)
	if err != nil {
		return nil, err
	}
	report.DriftReport = driftRep
	if shouldPersistGitManifest {
		if err := persistGitSyncManifest(store, pendingGitHeadSHA, effectiveMaxGitCommits); err != nil {
			return nil, err
		}
	}
	return report, nil
}

func normRelPath(p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	p = strings.TrimPrefix(p, "./")
	return p
}

func docBaseUnchanged(fp storedDocFingerprint, d parsedMarkdownDoc) bool {
	if fp.SourceKind != d.sourceKind ||
		fp.SourcePath != d.relPath ||
		fp.Title != d.title ||
		fp.BodyText != d.bodyText {
		return false
	}
	if fp.ValidUntil.Valid != (d.meta.validUntil != nil) {
		return false
	}
	if fp.ValidUntil.Valid && d.meta.validUntil != nil && fp.ValidUntil.Int64 != *d.meta.validUntil {
		return false
	}
	return true
}

func docChunkUnchanged(fp storedDocFingerprint, ch model.VectorChunk) bool {
	if fp.SourceKind != ch.SourceKind ||
		fp.SourcePath != ch.SourcePath ||
		fp.Title != ch.Title ||
		fp.BodyText != ch.BodyText ||
		fp.ContextPrefix != ch.ContextPrefix {
		return false
	}
	if fp.ValidUntil.Valid != (ch.ValidUntil != nil) {
		return false
	}
	if fp.ValidUntil.Valid && ch.ValidUntil != nil && fp.ValidUntil.Int64 != *ch.ValidUntil {
		return false
	}
	return true
}

func loadActiveFilePathsForGen(store *sqlite.Store, viewGen int64) ([]string, error) {
	rows, err := store.DB().Query(`SELECT file_path FROM file_blobs WHERE view_gen = ? ORDER BY file_path ASC`, viewGen)
	if err != nil {
		return nil, fmt.Errorf("list file_blobs paths for view_gen %d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan file_blob path: %w", err)
		}
		if norm := normRelPath(p); norm != "" {
			out = append(out, norm)
		}
	}
	return out, rows.Err()
}

func loadStoredDeterministicCodePaths(store *sqlite.Store) ([]string, error) {
	rows, err := store.DB().Query(`SELECT DISTINCT source_path FROM vector_chunks
		WHERE author_type = 'deterministic'
		  AND source_kind IN ('code', 'invariant', 'constraint')
		  AND source_path <> ''`)
	if err != nil {
		return nil, fmt.Errorf("list stored deterministic code paths: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan deterministic code path: %w", err)
		}
		if norm := normRelPath(p); norm != "" {
			out = append(out, norm)
		}
	}
	return out, rows.Err()
}

func loadFileBlobForPath(store *sqlite.Store, viewGen int64, relPath string) (model.FileBlob, bool, error) {
	var fb model.FileBlob
	var layer string
	var compressed, offsetsBlob []byte
	err := store.DB().QueryRow(`SELECT
		file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets
		FROM file_blobs
		WHERE view_gen = ? AND file_path = ?
		LIMIT 1`, viewGen, relPath,
	).Scan(
		&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer,
		&fb.SHA256, &fb.ByteLen, &fb.LineCount, &compressed, &offsetsBlob,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return model.FileBlob{}, false, nil
	}
	if err != nil {
		return model.FileBlob{}, false, fmt.Errorf("query file_blob %q: %w", relPath, err)
	}
	raw, err := sqlite.DecompressBlob(compressed)
	if err != nil {
		return model.FileBlob{}, false, fmt.Errorf("decompress file_blob %q: %w", relPath, err)
	}
	fb.Layer = model.Layer(layer)
	fb.Content = raw
	fb.LineOffsets = sqlite.DecodeLineOffsets(offsetsBlob)
	if len(fb.LineOffsets) == 0 && len(raw) > 0 {
		fb.LineOffsets = sqlite.ComputeLineOffsets(raw)
	}
	return fb, true, nil
}

var deterministicMarkdownSourceKinds = []string{
	"adr", "policy", "incident", "pr", "doc", "decision", "invariant",
}

func loadStoredDeterministicDocFingerprints(store *sqlite.Store) (map[string]storedDocFingerprint, error) {
	// Query one source_kind at a time so SQLite's planner uses idx_vc_active_kind
	// instead of falling back to a full vector_chunks table scan across code blobs.
	out := make(map[string]storedDocFingerprint)
	for _, kind := range deterministicMarkdownSourceKinds {
		rows, err := store.DB().Query(`SELECT
			chunk_id, source_kind, source_path, title, body_text, context_prefix, valid_from, valid_until
			FROM vector_chunks
			WHERE source_kind = ?
			  AND author_type = 'deterministic'
			  AND (language = 'markdown' OR language = '')
			  AND source_path <> ''`, kind)
		if err != nil {
			return nil, fmt.Errorf("list stored deterministic markdown chunks (kind=%s): %w", kind, err)
		}
		for rows.Next() {
			var fp storedDocFingerprint
			if err := rows.Scan(
				&fp.ChunkID, &fp.SourceKind, &fp.SourcePath, &fp.Title,
				&fp.BodyText, &fp.ContextPrefix, &fp.ValidFrom, &fp.ValidUntil,
			); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan stored markdown fingerprint: %w", err)
			}
			out[fp.ChunkID] = fp
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func currentGitHeadSHA(ctx context.Context, root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	res, err := execguard.NewRunner().Run(ctx, "git", []string{"-C", root, "rev-parse", "HEAD"}, execguard.Options{
		Timeout:        10 * time.Second,
		MaxOutputBytes: 4096,
		ExtraEnv:       execguard.GitIsolatedEnv(),
		IsolatedHome:   true,
	})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(res.Stdout))
}

func persistGitSyncManifest(store *sqlite.Store, headSHA string, maxCommits int) error {
	if store == nil || headSHA == "" {
		return nil
	}
	if maxCommits <= 0 {
		maxCommits = defaultMaxGitCommits
	}
	if err := store.SetManifestKey(manifestKeyGitLastHeadSHA, headSHA); err != nil {
		return err
	}
	return store.SetManifestKey(manifestKeyGitLastMaxCommits, strconv.Itoa(maxCommits))
}

func hasPendingIncrementalGitCommitsCached(
	ctx context.Context,
	store *sqlite.Store,
	root string,
	maxCommits int,
) (headSHA string, existingCRIDs map[string]struct{}, pending bool, cacheHit bool, err error) {
	if maxCommits <= 0 {
		maxCommits = defaultMaxGitCommits
	}
	headSHA = currentGitHeadSHA(ctx, root)
	if headSHA != "" {
		storedHead, hasHead, err := store.GetManifestKey(manifestKeyGitLastHeadSHA)
		if err != nil {
			return "", nil, false, false, err
		}
		storedMaxStr, hasMax, err := store.GetManifestKey(manifestKeyGitLastMaxCommits)
		if err != nil {
			return "", nil, false, false, err
		}
		if hasHead && hasMax && storedHead == headSHA {
			if storedMax, convErr := strconv.Atoi(strings.TrimSpace(storedMaxStr)); convErr == nil && storedMax >= maxCommits {
				return headSHA, nil, false, true, nil
			}
		}
	}

	existingCRIDs, err = store.ListChangeRequestIDs()
	if err != nil {
		return headSHA, nil, false, false, fmt.Errorf("list existing change_requests: %w", err)
	}
	pending, err = hasPendingIncrementalGitCommits(ctx, root, maxCommits, existingCRIDs)
	if err != nil {
		return headSHA, nil, false, false, err
	}
	return headSHA, existingCRIDs, pending, false, nil
}
