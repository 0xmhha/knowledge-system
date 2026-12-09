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
	"strings"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

const (
	defaultEmbedBatchSize = 32
	maxCodeChunkBodyBytes = 8192
	maxEmbedInputBytes    = 6000
)

// IngestOptions configures unified knowledge ingestion for a workspace.
type IngestOptions struct {
	Root            string
	ViewGen         int64
	MaxGitCommits   int
	SkipCode        bool
	SkipConstraints bool
	SkipDocs        bool
	SkipGit         bool
	EmbedBatchSize  int
}

// IngestReport summarizes all chunks, links, history DAG records, and
// supersessions written by IngestWorkspace.
type IngestReport struct {
	ViewGen           int64
	CodeChunks        int
	ConstraintChunks  int
	DocChunks         int
	CommitChunks      int
	ChangeRequests    int
	SymbolChanges     int
	LinksWritten      int
	SupersededApplied int
	DriftReport       DriftReport
}

// IngestWorkspace runs the unified Wave V2-A knowledge ingestion pipeline over
// store for the specified (or active) viewGen:
//  1. Contextual code symbol chunks (source_kind='code', role='defines')
//  2. Multilingual source doc-comment constraints (ExtractMultilingualDocConstraints)
//  3. Markdown ADRs/policies/incidents/PRs (IngestMarkdownKnowledge + SupersedeVectorChunk)
//  4. Deterministic git diff hunk<->symbol history DAG (IngestGitHistory)
//
// All collected VectorChunks are batch-embedded via bridge.Embedder().EmbedBatch
// in batches of 32 (default), persisted with their N:M chunk_symbol_links,
// and followed by slab invalidation and zombie link cleanup.
func IngestWorkspace(ctx context.Context, store *sqlite.Store, bridge *vector.Bridge, opts IngestOptions) (*IngestReport, error) {
	if store == nil {
		return nil, errors.New("knowledge.IngestWorkspace: nil sqlite store")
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
		return nil, errors.New("knowledge.IngestWorkspace: no active view_gen")
	}

	symbols, err := loadAllSymbolsForGen(store, viewGen)
	if err != nil {
		return nil, err
	}
	blobs, err := loadAllFileBlobsForGen(store, viewGen)
	if err != nil {
		return nil, err
	}

	blobsByPath := make(map[string]model.FileBlob, len(blobs))
	blobPaths := make([]string, 0, len(blobs))
	for _, b := range blobs {
		norm := filepath.ToSlash(strings.TrimSpace(b.FilePath))
		blobsByPath[norm] = b
		blobPaths = append(blobPaths, norm)
	}
	sort.Strings(blobPaths)

	symsByFile := make(map[string][]model.Symbol)
	for _, s := range symbols {
		if s.FilePath == "" {
			continue
		}
		norm := filepath.ToSlash(strings.TrimSpace(s.FilePath))
		symsByFile[norm] = append(symsByFile[norm], s)
	}

	report := &IngestReport{ViewGen: viewGen}
	var allChunks []model.VectorChunk
	var allLinks []model.ChunkSymbolLink

	// Compute SHA-256 hashes of all symbol bodies for drift detection.
	symbolCodeHash := make(map[string]string, len(symbols))
	for _, s := range symbols {
		if s.SymbolID == "" || s.FilePath == "" {
			continue
		}
		norm := filepath.ToSlash(strings.TrimSpace(s.FilePath))
		fb, ok := blobsByPath[norm]
		if !ok {
			continue
		}
		if h := SymbolBodyHash(fb.Content, fb.LineOffsets, s); h != "" {
			symbolCodeHash[s.SymbolID] = h
		}
	}

	// (a) Contextual code symbol chunks.
	if !opts.SkipCode {
		for _, s := range symbols {
			if s.SymbolID == "" || s.Layer == model.LayerOutside {
				continue
			}
			if s.Kind == "file" || s.Kind == "module" {
				continue
			}
			if s.StartLine <= 0 || s.EndLine < s.StartLine || s.FilePath == "" {
				continue
			}
			norm := filepath.ToSlash(strings.TrimSpace(s.FilePath))
			fb, ok := blobsByPath[norm]
			if !ok {
				continue
			}
			body := sqlite.SliceLines(fb.Content, fb.LineOffsets, s.StartLine, s.EndLine)
			if strings.TrimSpace(body) == "" {
				body = strings.TrimSpace(s.Signature)
			}
			if body == "" {
				continue
			}
			codeHash := symbolCodeHash[s.SymbolID]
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
			ctxPrefix := formatCodeContextPrefix(norm, s.Kind, s.Language, title)

			allChunks = append(allChunks, model.VectorChunk{
				ChunkID:        chunkID,
				SourceKind:     "code",
				Language:       s.Language,
				Title:          title,
				BodyText:       body,
				ContextPrefix:  ctxPrefix,
				SourcePath:     norm,
				AuthorType:     "deterministic",
				RationaleSlot:  "summary",
				LinkedCodeHash: codeHash,
				DriftStatus:    "fresh",
			})
			allLinks = append(allLinks, model.ChunkSymbolLink{
				ChunkID:    chunkID,
				SymbolID:   s.SymbolID,
				Role:       "defines",
				Weight:     1.0,
				Provenance: "deterministic",
			})
			report.CodeChunks++
		}
	}

	// (b) Multilingual source doc-comment constraints.
	if !opts.SkipConstraints {
		for _, relPath := range blobPaths {
			fb := blobsByPath[relPath]
			fileSyms := symsByFile[relPath]
			if len(fileSyms) == 0 || len(fb.Content) == 0 {
				continue
			}
			cChunks, cLinks := ExtractMultilingualDocConstraints(relPath, fb.Content, fileSyms)
			allChunks = append(allChunks, cChunks...)
			allLinks = append(allLinks, cLinks...)
			report.ConstraintChunks += len(cChunks)
		}
	}

	// (c) Markdown ADRs, policies, incidents, PRs, docs.
	var supersedeEdges []SupersedeEdge
	if !opts.SkipDocs && strings.TrimSpace(opts.Root) != "" {
		docChunks, docLinks, supEdges := IngestMarkdownKnowledge(opts.Root, symbols)
		// Stamp primary linked symbol's code hash onto ADR/policy/doc chunks so
		// symbol modifications trigger suspect_drift checks on stale docs too.
		firstSymByChunk := make(map[string]string, len(docLinks))
		for _, l := range docLinks {
			if _, exists := firstSymByChunk[l.ChunkID]; !exists && l.SymbolID != "" {
				firstSymByChunk[l.ChunkID] = l.SymbolID
			}
		}
		for i := range docChunks {
			if docChunks[i].LinkedCodeHash == "" {
				if symID := firstSymByChunk[docChunks[i].ChunkID]; symID != "" {
					docChunks[i].LinkedCodeHash = symbolCodeHash[symID]
				}
			}
		}
		allChunks = append(allChunks, docChunks...)
		allLinks = append(allLinks, docLinks...)
		supersedeEdges = supEdges
		report.DocChunks += len(docChunks)
	}

	// (d) Git commit history DAG.
	maxGitCommits := opts.MaxGitCommits
	if maxGitCommits <= 0 {
		maxGitCommits = defaultMaxGitCommits
	}
	if !opts.SkipGit && strings.TrimSpace(opts.Root) != "" {
		gitRes, err := IngestGitHistory(ctx, opts.Root, symbols, maxGitCommits)
		if err != nil {
			return nil, fmt.Errorf("ingest git history: %w", err)
		}
		if err := store.InsertChangeRequests(gitRes.ChangeRequests); err != nil {
			return nil, fmt.Errorf("insert change_requests: %w", err)
		}
		if err := store.InsertSymbolChanges(gitRes.SymbolChanges); err != nil {
			return nil, fmt.Errorf("insert symbol_changes: %w", err)
		}
		report.ChangeRequests = len(gitRes.ChangeRequests)
		report.SymbolChanges = len(gitRes.SymbolChanges)

		allChunks = append(allChunks, gitRes.Chunks...)
		allLinks = append(allLinks, gitRes.Links...)
		report.CommitChunks += len(gitRes.Chunks)
	}

	// Deduplicate chunks by ChunkID (later non-code metadata wins if collision,
	// though namespaces code:/domain:#/adr:#/invariant:/commit: are disjoint).
	dedupedChunks := deduplicateChunks(allChunks)
	dedupedLinks := normalizeAndDedupLinks(allLinks)

	batchSize := opts.EmbedBatchSize
	if batchSize <= 0 {
		batchSize = defaultEmbedBatchSize
	}
	if err := embedChunksInBatches(ctx, bridge.Embedder(), dedupedChunks, batchSize); err != nil {
		return nil, err
	}

	if err := store.InsertVectorChunks(dedupedChunks); err != nil {
		return nil, fmt.Errorf("insert vector_chunks: %w", err)
	}
	if err := store.InsertChunkSymbolLinks(dedupedLinks); err != nil {
		return nil, fmt.Errorf("insert chunk_symbol_links: %w", err)
	}
	report.LinksWritten = len(dedupedLinks)

	for _, edge := range supersedeEdges {
		if err := store.SupersedeVectorChunk(edge.OldChunkID, edge.NewChunkID, edge.AtUnix); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("supersede %q -> %q: %w", edge.OldChunkID, edge.NewChunkID, err)
		}
		report.SupersededApplied++
	}

	driftRep, err := SyncDriftAndZombies(store, bridge, viewGen, nil)
	if err != nil {
		return nil, err
	}
	report.DriftReport = driftRep

	if !opts.SkipGit && strings.TrimSpace(opts.Root) != "" {
		if headSHA := currentGitHeadSHA(ctx, opts.Root); headSHA != "" {
			if err := persistGitSyncManifest(store, headSHA, maxGitCommits); err != nil {
				return nil, err
			}
		}
	}

	bridge.InvalidateSlab()
	return report, nil
}

func embedChunksInBatches(ctx context.Context, emb vector.Embedder, chunks []model.VectorChunk, batchSize int) error {
	if len(chunks) == 0 {
		return nil
	}
	if emb == nil {
		emb = vector.NewLocalHashEmbedder(vector.DefaultDims)
	}
	if batchSize <= 0 {
		batchSize = defaultEmbedBatchSize
	}
	modelName := emb.ModelName()

	for start := 0; start < len(chunks); start += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + batchSize
		if end > len(chunks) {
			end = len(chunks)
		}

		texts := make([]string, end-start)
		for i := start; i < end; i++ {
			texts[i-start] = buildChunkEmbedText(chunks[i])
		}
		vecs, err := emb.EmbedBatch(ctx, texts)
		if err != nil {
			return fmt.Errorf("embed batch [%d:%d]: %w", start, end, err)
		}
		if len(vecs) != len(texts) {
			return fmt.Errorf("embed batch [%d:%d]: expected %d vectors, got %d", start, end, len(texts), len(vecs))
		}
		for i := start; i < end; i++ {
			vec := vecs[i-start]
			chunks[i].VecF32 = vec
			chunks[i].Dims = len(vec)
			if chunks[i].EmbedModel == "" {
				chunks[i].EmbedModel = modelName
			}
			chunks[i].VecInt8, chunks[i].VecScale = vector.QuantizeInt8(vec)
		}
	}
	return nil
}

func buildChunkEmbedText(ch model.VectorChunk) string {
	var b strings.Builder
	if ch.ContextPrefix != "" {
		b.WriteString(ch.ContextPrefix)
		b.WriteByte('\n')
	}
	if ch.Title != "" {
		b.WriteString(ch.Title)
		b.WriteByte('\n')
	}
	body := ch.BodyText
	if len(body) > maxEmbedInputBytes {
		body = truncateUTF8(body, maxEmbedInputBytes)
	}
	b.WriteString(body)
	return strings.TrimSpace(b.String())
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func deduplicateChunks(chunks []model.VectorChunk) []model.VectorChunk {
	if len(chunks) == 0 {
		return nil
	}
	posByID := make(map[string]int, len(chunks))
	out := make([]model.VectorChunk, 0, len(chunks))
	for _, ch := range chunks {
		if ch.ChunkID == "" {
			continue
		}
		if idx, exists := posByID[ch.ChunkID]; exists {
			out[idx] = ch
			continue
		}
		posByID[ch.ChunkID] = len(out)
		out = append(out, ch)
	}
	return out
}

func normalizeAndDedupLinks(links []model.ChunkSymbolLink) []model.ChunkSymbolLink {
	if len(links) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(links))
	out := make([]model.ChunkSymbolLink, 0, len(links))
	for _, l := range links {
		if l.ChunkID == "" || l.SymbolID == "" || l.Role == "" {
			continue
		}
		if l.Weight == 0 {
			l.Weight = 1.0
		}
		if l.Provenance == "" {
			l.Provenance = "deterministic"
		}
		key := l.ChunkID + "\x00" + l.SymbolID + "\x00" + l.Role
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, l)
	}
	return out
}

func formatCodeContextPrefix(relPath, kind, lang, name string) string {
	parts := make([]string, 0, 4)
	if relPath != "" {
		parts = append(parts, "path: "+relPath)
	}
	if kind != "" {
		parts = append(parts, "kind: "+kind)
	}
	if lang != "" {
		parts = append(parts, "lang: "+lang)
	}
	if name != "" {
		parts = append(parts, "symbol: "+name)
	}
	return strings.Join(parts, " | ")
}

func loadAllSymbolsForGen(store *sqlite.Store, viewGen int64) ([]model.Symbol, error) {
	rows, err := store.DB().Query(`SELECT
		s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
		s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
		s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
		s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
		s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')
		FROM symbols s
		LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ?
		ORDER BY s.sym_pk ASC`, viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("query symbols for view_gen %d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()
	return scanSymbolRows(rows)
}

func loadAllFileBlobsForGen(store *sqlite.Store, viewGen int64) ([]model.FileBlob, error) {
	rows, err := store.DB().Query(`SELECT
		file_id, view_gen, file_path, language, layer, sha256, byte_len, line_count, content_zstd, line_offsets
		FROM file_blobs
		WHERE view_gen = ?
		ORDER BY file_path ASC`, viewGen,
	)
	if err != nil {
		return nil, fmt.Errorf("query file_blobs for view_gen %d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	var out []model.FileBlob
	for rows.Next() {
		var fb model.FileBlob
		var layer string
		var compressed, offsetsBlob []byte
		if err := rows.Scan(
			&fb.FileID, &fb.ViewGen, &fb.FilePath, &fb.Language, &layer,
			&fb.SHA256, &fb.ByteLen, &fb.LineCount, &compressed, &offsetsBlob,
		); err != nil {
			return nil, fmt.Errorf("scan file_blob: %w", err)
		}
		raw, err := sqlite.DecompressBlob(compressed)
		if err != nil {
			return nil, fmt.Errorf("decompress file_blob %q: %w", fb.FilePath, err)
		}
		fb.Layer = model.Layer(layer)
		fb.Content = raw
		fb.LineOffsets = sqlite.DecodeLineOffsets(offsetsBlob)
		if len(fb.LineOffsets) == 0 && len(raw) > 0 {
			fb.LineOffsets = sqlite.ComputeLineOffsets(raw)
		}
		out = append(out, fb)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate file_blobs: %w", err)
	}
	return out, nil
}
