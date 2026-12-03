package vector

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

// DefaultMaxPerFile caps candidates from any single file during hybrid fusion
// when file paths are known, preserving result diversity.
const DefaultMaxPerFile = 3

var defaultRationaleRoles = []string{"constrains", "motivates", "changes", "defines"}

// Bridge coordinates vector embeddings, SQLite v2 vector_chunks storage,
// bidirectional N:M chunk_symbol_links lookups, and continuous-alpha fusion.
type Bridge struct {
	store    *sqlite.Store
	embedder Embedder
}

// NewBridge creates a Vector-Graph Bridge backed by store and embedder.
// When embedder is nil, a 256-dim LocalHashEmbedder is used.
func NewBridge(store *sqlite.Store, embedder Embedder) *Bridge {
	if embedder == nil {
		embedder = NewLocalHashEmbedder(DefaultDims)
	}
	return &Bridge{
		store:    store,
		embedder: embedder,
	}
}

// Embedder returns the configured Embedder.
func (b *Bridge) Embedder() Embedder { return b.embedder }

// Store returns the underlying SQLite v2 store.
func (b *Bridge) Store() *sqlite.Store { return b.store }

// LinkedRationale represents a rationale/constraint chunk resolved via the
// Graph -> Vector reverse N:M join over chunk_symbol_links.
type LinkedRationale struct {
	Chunk     model.VectorChunk
	Link      model.ChunkSymbolLink
	SymbolIDs []string
}

// SearchOptions configures SearchVectorKNN.
type SearchOptions struct {
	TopK         int
	SourceKinds  []string
	VerifiedOnly bool
	MinScore     float64
}

// VectorHit pairs a matched VectorChunk with its cosine similarity score and
// N:M linked symbol IDs.
type VectorHit struct {
	Chunk           model.VectorChunk
	Score           float64
	LinkedSymbolIDs []string
	Links           []model.ChunkSymbolLink
}

// CandidateMeta supplies optional symbol metadata for verification/provenance
// boosting and per-file diversity capping in hybrid fusion.
type CandidateMeta struct {
	FilePath   string
	Provenance model.ProvenanceTier
	Verified   bool
}

// FusionOptions configures FuseHybridWithMeta.
type FusionOptions struct {
	MaxPerFile        int     // <= 0 disables cap when FilePath is empty; defaults to DefaultMaxPerFile when 0
	GraphWeight       float64 // share allocated to graphScores in [0, 1]; default 0.20
	VerifiedBoost     float64 // additive boost for verified constraints; default 0.05
	ProvenanceBoost   float64 // max additive provenance boost; default 0.03
	DisableFileCap    bool
	OverrideAlpha     *float64
}

// FusedCandidate holds a ranked hybrid search candidate with normalized channel breakdown.
type FusedCandidate struct {
	ID          string
	Score       float64
	LexicalNorm float64
	VectorNorm  float64
	GraphNorm   float64
	Alpha       float64
	FilePath    string
}

// IndexChunk auto-embeds chunk (when VecF32 is empty) and persists chunk and its
// N:M symbol links atomically into vector_chunks and chunk_symbol_links.
func (b *Bridge) IndexChunk(ctx context.Context, chunk model.VectorChunk, links []model.ChunkSymbolLink) error {
	if b.store == nil {
		return errors.New("vector.Bridge: nil sqlite store")
	}
	if chunk.ChunkID == "" {
		return errors.New("vector.Bridge.IndexChunk: empty ChunkID")
	}
	if len(chunk.VecF32) == 0 {
		text := strings.TrimSpace(chunk.Title + "\n" + chunk.BodyText)
		vec, err := b.embedder.Embed(ctx, text)
		if err != nil {
			return fmt.Errorf("embed chunk %q: %w", chunk.ChunkID, err)
		}
		chunk.VecF32 = vec
		chunk.Dims = len(vec)
		if chunk.EmbedModel == "" {
			chunk.EmbedModel = b.embedder.ModelName()
		}
	}
	if chunk.Dims == 0 {
		chunk.Dims = len(chunk.VecF32)
	}
	if chunk.EmbedModel == "" {
		chunk.EmbedModel = b.embedder.ModelName()
	}

	if err := b.store.InsertVectorChunks([]model.VectorChunk{chunk}); err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}

	normLinks := make([]model.ChunkSymbolLink, len(links))
	for i, l := range links {
		if l.ChunkID == "" {
			l.ChunkID = chunk.ChunkID
		}
		if l.Weight == 0 {
			l.Weight = 1.0
		}
		if l.Provenance == "" {
			l.Provenance = "deterministic"
		}
		normLinks[i] = l
	}
	return b.store.InsertChunkSymbolLinks(normLinks)
}

// GetConstraintsForSymbols performs the Graph -> Vector reverse N:M lookup for
// symbolIDs over chunk_symbol_links (role IN ('constrains','motivates','changes','defines')),
// ordered by verified DESC, role priority, weight DESC, chunk_id ASC.
func (b *Bridge) GetConstraintsForSymbols(symbolIDs []string) ([]LinkedRationale, error) {
	if b.store == nil {
		return nil, errors.New("vector.Bridge: nil sqlite store")
	}
	cleanIDs := dedupNonEmptyStrings(symbolIDs)
	if len(cleanIDs) == 0 {
		return nil, nil
	}

	var q strings.Builder
	args := make([]any, 0, len(cleanIDs)+len(defaultRationaleRoles))
	q.WriteString(`SELECT csl.chunk_id, csl.symbol_id, csl.role, csl.weight, csl.provenance,
		vc.source_kind, vc.language, vc.title, vc.body_text, vc.verified, vc.created_at, vc.embed_model, vc.dims, vc.vec_f32
		FROM chunk_symbol_links csl
		JOIN vector_chunks vc ON vc.chunk_id = csl.chunk_id
		WHERE csl.symbol_id IN (` + sqlPlaceholders(len(cleanIDs)) + `)`)
	for _, id := range cleanIDs {
		args = append(args, id)
	}
	q.WriteString(` AND csl.role IN (` + sqlPlaceholders(len(defaultRationaleRoles)) + `)`)
	for _, r := range defaultRationaleRoles {
		args = append(args, r)
	}
	q.WriteString(` ORDER BY vc.verified DESC,
		CASE csl.role
			WHEN 'constrains' THEN 1
			WHEN 'motivates' THEN 2
			WHEN 'changes' THEN 3
			WHEN 'defines' THEN 4
			ELSE 5
		END ASC,
		csl.weight DESC,
		vc.chunk_id ASC,
		csl.symbol_id ASC`)

	rows, err := b.store.DB().Query(q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get constraints for symbols: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type groupKey struct {
		chunkID string
		role    string
	}
	byKey := make(map[groupKey]int)
	var out []LinkedRationale

	for rows.Next() {
		var link model.ChunkSymbolLink
		var chunk model.VectorChunk
		var verified int
		var vecBlob []byte
		if err := rows.Scan(
			&link.ChunkID, &link.SymbolID, &link.Role, &link.Weight, &link.Provenance,
			&chunk.SourceKind, &chunk.Language, &chunk.Title, &chunk.BodyText,
			&verified, &chunk.CreatedAt, &chunk.EmbedModel, &chunk.Dims, &vecBlob,
		); err != nil {
			return nil, fmt.Errorf("scan constraint rationale: %w", err)
		}
		chunk.ChunkID = link.ChunkID
		chunk.Verified = verified != 0
		chunk.VecF32 = DecodeFloat32s(vecBlob)

		k := groupKey{chunkID: link.ChunkID, role: link.Role}
		if idx, exists := byKey[k]; exists {
			out[idx].SymbolIDs = appendUnique(out[idx].SymbolIDs, link.SymbolID)
			continue
		}
		byKey[k] = len(out)
		out = append(out, LinkedRationale{
			Chunk:     chunk,
			Link:      link,
			SymbolIDs: []string{link.SymbolID},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate constraint rationales: %w", err)
	}
	return out, nil
}

// SearchVectorKNN runs dense cosine KNN over vector_chunks with optional
// SourceKinds and VerifiedOnly filters, then expands N:M linked symbol_ids.
func (b *Bridge) SearchVectorKNN(ctx context.Context, query string, opts SearchOptions) ([]VectorHit, error) {
	if b.store == nil {
		return nil, errors.New("vector.Bridge: nil sqlite store")
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if opts.TopK <= 0 {
		opts.TopK = 10
	}

	qVec, err := b.embedder.Embed(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed search query: %w", err)
	}
	if len(qVec) == 0 {
		return nil, nil
	}

	var q strings.Builder
	var args []any
	q.WriteString(`SELECT chunk_id, source_kind, language, title, body_text, verified, created_at, embed_model, dims, vec_f32
		FROM vector_chunks WHERE 1=1`)
	if len(opts.SourceKinds) > 0 {
		q.WriteString(` AND source_kind IN (` + sqlPlaceholders(len(opts.SourceKinds)) + `)`)
		for _, sk := range opts.SourceKinds {
			args = append(args, sk)
		}
	}
	if opts.VerifiedOnly {
		q.WriteString(` AND verified = 1`)
	}

	rows, err := b.store.DB().QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query vector_chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hits []VectorHit
	for rows.Next() {
		var ch model.VectorChunk
		var verified int
		var vecBlob []byte
		if err := rows.Scan(
			&ch.ChunkID, &ch.SourceKind, &ch.Language, &ch.Title, &ch.BodyText,
			&verified, &ch.CreatedAt, &ch.EmbedModel, &ch.Dims, &vecBlob,
		); err != nil {
			return nil, fmt.Errorf("scan vector_chunk: %w", err)
		}
		ch.Verified = verified != 0
		ch.VecF32 = DecodeFloat32s(vecBlob)
		score := float64(CosineSimilarity(qVec, ch.VecF32))
		if opts.MinScore > 0 && score < opts.MinScore {
			continue
		}
		hits = append(hits, VectorHit{
			Chunk: ch,
			Score: score,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vector_chunks: %w", err)
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Chunk.Verified != hits[j].Chunk.Verified {
			return hits[i].Chunk.Verified
		}
		return hits[i].Chunk.ChunkID < hits[j].Chunk.ChunkID
	})
	if len(hits) > opts.TopK {
		hits = hits[:opts.TopK]
	}

	if err := b.populateChunkLinks(ctx, hits); err != nil {
		return nil, err
	}
	return hits, nil
}

func (b *Bridge) populateChunkLinks(ctx context.Context, hits []VectorHit) error {
	if len(hits) == 0 {
		return nil
	}
	chunkIdx := make(map[string]int, len(hits))
	args := make([]any, 0, len(hits))
	for i, h := range hits {
		chunkIdx[h.Chunk.ChunkID] = i
		args = append(args, h.Chunk.ChunkID)
	}

	query := `SELECT chunk_id, symbol_id, role, weight, provenance
		FROM chunk_symbol_links
		WHERE chunk_id IN (` + sqlPlaceholders(len(args)) + `)
		ORDER BY weight DESC, symbol_id ASC, role ASC`
	rows, err := b.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("expand chunk_symbol_links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var l model.ChunkSymbolLink
		if err := rows.Scan(&l.ChunkID, &l.SymbolID, &l.Role, &l.Weight, &l.Provenance); err != nil {
			return fmt.Errorf("scan chunk_symbol_link: %w", err)
		}
		if idx, ok := chunkIdx[l.ChunkID]; ok {
			hits[idx].Links = append(hits[idx].Links, l)
			hits[idx].LinkedSymbolIDs = appendUnique(hits[idx].LinkedSymbolIDs, l.SymbolID)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate chunk_symbol_links: %w", err)
	}
	return nil
}

// AlphaForQueryKind returns the continuous lexical-vs-vector blending weight
// alpha in [0.30, 0.85] for the given queryKind.
func AlphaForQueryKind(queryKind string) float64 {
	switch strings.ToLower(strings.TrimSpace(queryKind)) {
	case "exact", "identifier", "regex", "code", "symbol":
		return 0.85
	case "mixed", "semi_structured", "symbol_nl":
		return 0.60
	case "nl", "natural_language", "symptom", "korean", "root_cause":
		return 0.30
	default:
		return 0.55
	}
}

// FuseHybridContinuousAlpha performs continuous-alpha hybrid fusion across
// lexical, vector, and graph scores using adaptive alpha(queryKind) and
// min-max normalization.
func FuseHybridContinuousAlpha(lexicalScores, vectorScores, graphScores map[string]float64, queryKind string) []FusedCandidate {
	return FuseHybridWithMeta(lexicalScores, vectorScores, graphScores, queryKind, nil, FusionOptions{})
}

// FuseHybridWithMeta performs continuous-alpha hybrid fusion with optional
// per-candidate provenance/verification boosts and per-file diversity capping.
func FuseHybridWithMeta(
	lexicalScores, vectorScores, graphScores map[string]float64,
	queryKind string,
	meta map[string]CandidateMeta,
	opts FusionOptions,
) []FusedCandidate {
	ids := collectCandidateIDs(lexicalScores, vectorScores, graphScores)
	if len(ids) == 0 {
		return nil
	}

	normLex := minMaxNormalize(lexicalScores)
	normVec := minMaxNormalize(vectorScores)
	normGraph := minMaxNormalize(graphScores)

	alpha := AlphaForQueryKind(queryKind)
	if opts.OverrideAlpha != nil {
		a := *opts.OverrideAlpha
		if a < 0 {
			a = 0
		} else if a > 1 {
			a = 1
		}
		alpha = a
	}

	graphWeight := opts.GraphWeight
	if graphWeight <= 0 || graphWeight >= 1 {
		graphWeight = 0.20
	}
	verifiedBoost := opts.VerifiedBoost
	if verifiedBoost == 0 {
		verifiedBoost = 0.05
	}
	provBoost := opts.ProvenanceBoost
	if provBoost == 0 {
		provBoost = 0.03
	}
	maxPerFile := opts.MaxPerFile
	if maxPerFile <= 0 {
		maxPerFile = DefaultMaxPerFile
	}

	candidates := make([]FusedCandidate, 0, len(ids))
	for _, id := range ids {
		lx := normLex[id]
		vx := normVec[id]
		gx := normGraph[id]

		textScore := alpha*lx + (1.0-alpha)*vx
		score := (1.0-graphWeight)*textScore + graphWeight*gx

		var fp string
		if m, ok := meta[id]; ok {
			fp = m.FilePath
			if m.Verified {
				score += verifiedBoost
			}
			if m.Provenance > 0 {
				score += provBoost * (float64(m.Provenance) / float64(model.TierCompilerVerified))
			}
		}

		candidates = append(candidates, FusedCandidate{
			ID:          id,
			Score:       score,
			LexicalNorm: lx,
			VectorNorm:  vx,
			GraphNorm:   gx,
			Alpha:       alpha,
			FilePath:    fp,
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		return candidates[i].ID < candidates[j].ID
	})

	if opts.DisableFileCap || maxPerFile <= 0 {
		return candidates
	}

	fileCounts := make(map[string]int)
	filtered := make([]FusedCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.FilePath != "" {
			if fileCounts[c.FilePath] >= maxPerFile {
				continue
			}
			fileCounts[c.FilePath]++
		}
		filtered = append(filtered, c)
	}
	return filtered
}

var (
	reConstraintNum = regexp.MustCompile(`(?i)(?:domain\s+)?(?:constraint|invariant)\s*#(\d+)`)
	reADRNum        = regexp.MustCompile(`(?i)\bADR[-#\s]*(\d+)`)
	reMarker        = regexp.MustCompile(`(?i)\b(constraint|invariant|do\s+not\s+delete|never\s+delete|must\s+not|do\s+not\s+remove|rationale|adr[-\s#]*\d+)\b`)
)

type commentBlock struct {
	startLine int
	endLine   int
	text      string
}

// ExtractDocConstraintsFromSource scans source content for explicit CONSTRAINT,
// INVARIANT, DO NOT DELETE / NEVER DELETE, RATIONALE, and ADR doc-comment
// blocks, linking them to adjacent or enclosing symbols with role="constrains"
// and verified=true.
func ExtractDocConstraintsFromSource(filePath string, content []byte, symbols []model.Symbol) ([]model.VectorChunk, []model.ChunkSymbolLink) {
	if len(content) == 0 || len(symbols) == 0 {
		return nil, nil
	}
	blocks := parseCommentBlocks(string(content))
	if len(blocks) == 0 {
		return nil, nil
	}

	lang := detectLanguage(filePath, symbols)
	chunkMap := make(map[string]*model.VectorChunk)
	var chunkOrder []string
	linkSeen := make(map[string]struct{})
	var links []model.ChunkSymbolLink

	for _, blk := range blocks {
		if !reMarker.MatchString(blk.text) {
			continue
		}
		matchedSyms := matchSymbolsForComment(blk, symbols)
		if len(matchedSyms) == 0 {
			continue
		}

		chunkID, title, sourceKind := deriveConstraintIdentity(filePath, blk)
		ch, exists := chunkMap[chunkID]
		if !exists {
			ch = &model.VectorChunk{
				ChunkID:    chunkID,
				SourceKind: sourceKind,
				Language:   lang,
				Title:      title,
				BodyText:   blk.text,
				Verified:   true,
			}
			chunkMap[chunkID] = ch
			chunkOrder = append(chunkOrder, chunkID)
		} else {
			ch.BodyText = mergeUniqueTextLines(ch.BodyText, blk.text)
		}

		for _, sym := range matchedSyms {
			if sym.SymbolID == "" {
				continue
			}
			key := chunkID + "\x00" + sym.SymbolID + "\x00constrains"
			if _, dup := linkSeen[key]; dup {
				continue
			}
			linkSeen[key] = struct{}{}
			links = append(links, model.ChunkSymbolLink{
				ChunkID:    chunkID,
				SymbolID:   sym.SymbolID,
				Role:       "constrains",
				Weight:     1.0,
				Provenance: "deterministic",
			})
		}
	}

	chunks := make([]model.VectorChunk, 0, len(chunkOrder))
	for _, id := range chunkOrder {
		chunks = append(chunks, *chunkMap[id])
	}
	return chunks, links
}

func parseCommentBlocks(src string) []commentBlock {
	lines := strings.Split(src, "\n")
	var blocks []commentBlock

	i := 0
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])

		// Single-line comment run (// or #).
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") {
			prefix := "//"
			if strings.HasPrefix(trimmed, "#") {
				prefix = "#"
			}
			start := i + 1
			var body []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if !strings.HasPrefix(t, prefix) {
					break
				}
				cleaned := strings.TrimSpace(strings.TrimPrefix(t, prefix))
				if cleaned != "" {
					body = append(body, cleaned)
				}
				i++
			}
			if len(body) > 0 {
				blocks = append(blocks, commentBlock{
					startLine: start,
					endLine:   i,
					text:      strings.Join(body, "\n"),
				})
			}
			continue
		}

		// Block comment /* ... */.
		if idx := strings.Index(trimmed, "/*"); idx >= 0 {
			start := i + 1
			var body []string
			for i < len(lines) {
				line := lines[i]
				if start == i+1 {
					if pos := strings.Index(line, "/*"); pos >= 0 {
						line = line[pos+2:]
					}
				}
				endPos := strings.Index(line, "*/")
				if endPos >= 0 {
					line = line[:endPos]
				}
				cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "*"))
				if cleaned != "" {
					body = append(body, cleaned)
				}
				i++
				if endPos >= 0 {
					break
				}
			}
			if len(body) > 0 {
				blocks = append(blocks, commentBlock{
					startLine: start,
					endLine:   i,
					text:      strings.Join(body, "\n"),
				})
			}
			continue
		}

		i++
	}
	return blocks
}

func matchSymbolsForComment(blk commentBlock, symbols []model.Symbol) []model.Symbol {
	// 1. Doc comment immediately preceding symbol start line (allowing up to 1 blank/annotation line).
	var preceded []model.Symbol
	bestDist := 3
	for _, s := range symbols {
		if s.StartLine <= 0 {
			continue
		}
		dist := s.StartLine - blk.endLine
		if dist >= 1 && dist <= 2 {
			if dist < bestDist {
				bestDist = dist
				preceded = []model.Symbol{s}
			} else if dist == bestDist {
				preceded = append(preceded, s)
			}
		}
	}
	if len(preceded) > 0 {
		return preceded
	}

	// 2. Inline or body comment enclosed inside symbol [StartLine, EndLine];
	// pick the narrowest enclosing symbol so method comments attach to the method.
	var enclosing []model.Symbol
	bestSpan := int(^uint(0) >> 1)
	for _, s := range symbols {
		if s.StartLine <= 0 || s.EndLine < s.StartLine {
			continue
		}
		if blk.startLine >= s.StartLine && blk.endLine <= s.EndLine {
			span := s.EndLine - s.StartLine
			if span < bestSpan {
				bestSpan = span
				enclosing = []model.Symbol{s}
			} else if span == bestSpan {
				enclosing = append(enclosing, s)
			}
		}
	}
	return enclosing
}

func deriveConstraintIdentity(filePath string, blk commentBlock) (chunkID, title, sourceKind string) {
	if m := reConstraintNum.FindStringSubmatch(blk.text); len(m) == 2 {
		num := m[1]
		return "domain:#" + num, "Domain Constraint #" + num, "invariant"
	}
	if m := reADRNum.FindStringSubmatch(blk.text); len(m) == 2 {
		num := m[1]
		return "adr:#" + num, "ADR #" + num, "adr"
	}
	cleanPath := filepath.ToSlash(strings.TrimSpace(filePath))
	if cleanPath == "" {
		cleanPath = "source"
	}
	firstLine := strings.SplitN(blk.text, "\n", 2)[0]
	if len(firstLine) > 80 {
		firstLine = firstLine[:80]
	}
	return fmt.Sprintf("invariant:%s:%d", cleanPath, blk.startLine), firstLine, "invariant"
}

func detectLanguage(filePath string, symbols []model.Symbol) string {
	for _, s := range symbols {
		if s.Language != "" {
			return s.Language
		}
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return "go"
	case ".py":
		return "py"
	case ".ts", ".tsx":
		return "ts"
	case ".js", ".jsx":
		return "js"
	case ".rs":
		return "rs"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".hpp":
		return "cpp"
	case ".java":
		return "java"
	case ".sol":
		return "sol"
	default:
		return ""
	}
}

func mergeUniqueTextLines(existing, addition string) string {
	seen := make(map[string]struct{})
	var merged []string
	for _, src := range []string{existing, addition} {
		for _, line := range strings.Split(src, "\n") {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			merged = append(merged, line)
		}
	}
	return strings.Join(merged, "\n")
}

func collectCandidateIDs(maps ...map[string]float64) []string {
	seen := make(map[string]struct{})
	var ids []string
	for _, m := range maps {
		for id := range m {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func minMaxNormalize(scores map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(scores))
	if len(scores) == 0 {
		return out
	}
	first := true
	var minVal, maxVal float64
	for _, v := range scores {
		if first {
			minVal, maxVal = v, v
			first = false
			continue
		}
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}
	span := maxVal - minVal
	if span == 0 {
		for k, v := range scores {
			if v > 0 {
				out[k] = 1.0
			} else {
				out[k] = 0.0
			}
		}
		return out
	}
	for k, v := range scores {
		out[k] = (v - minVal) / span
	}
	return out
}

func dedupNonEmptyStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func appendUnique(slice []string, item string) []string {
	for _, existing := range slice {
		if existing == item {
			return slice
		}
	}
	return append(slice, item)
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	out := make([]byte, 0, 2*n-1)
	out = append(out, '?')
	for i := 1; i < n; i++ {
		out = append(out, ',', '?')
	}
	return string(out)
}
