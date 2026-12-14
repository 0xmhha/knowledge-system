package cks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/graph"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/scope"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

const (
	maxDocChunkBytes = 4096
	embedBatchSize   = 32
)

// BuildOptions configures Engine.Build across cks, ckg, and ckv modes.
type BuildOptions struct {
	SrcRoot     string
	FromGraph   bool
	DocsRoot    string
	Incremental bool
	Scope       *spi.BuildScope
}

// BuildResult summarizes the artifacts and metrics produced by Engine.Build.
type BuildResult struct {
	Mode            EngineMode
	ViewGen         int64
	GraphReport     *graph.BuildReport
	GraphDelta      *spi.GraphDelta
	VectorReport    *vector.ProjectReport
	DocsIndexed     int
	DocsQuarantined int
	Duration        time.Duration
}

// WorkspaceStatus summarizes the current graph and vector state of the workspace.
type WorkspaceStatus struct {
	Mode         EngineMode
	ViewGen      int64
	Symbols      int
	Edges        int
	VectorChunks int
	EmbedModel   string
	EmbedDim     int
}

// Build builds or incrementally synchronizes the configured Engine subsystems.
func (e *Engine) Build(ctx context.Context, opts BuildOptions) (*BuildResult, error) {
	if e == nil {
		return nil, errors.New("cks.Build: nil Engine")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.readOnly {
		return nil, errors.New("cks.Build: engine opened in read-only mode")
	}

	start := time.Now()
	res := &BuildResult{Mode: e.mode}

	switch e.mode {
	case ModeGraphOnly:
		if err := e.buildGraphOnly(ctx, opts, res); err != nil {
			return nil, err
		}
	case ModeVectorOnly:
		if err := e.buildVectorOnly(ctx, opts, res); err != nil {
			return nil, err
		}
	default:
		if err := e.buildHybrid(ctx, opts, res); err != nil {
			return nil, err
		}
	}

	if err := e.runPostBuildExtensions(ctx); err != nil {
		return nil, err
	}

	res.Duration = time.Since(start)
	return res, nil
}

func (e *Engine) buildGraphOnly(ctx context.Context, opts BuildOptions, res *BuildResult) error {
	if e.graphBuilder == nil {
		return errors.New("cks.Build: graph builder not initialized")
	}
	rep, delta, err := e.runGraphBuild(ctx, opts)
	if err != nil {
		return err
	}
	res.ViewGen = rep.ViewGen
	res.GraphReport = &rep
	res.GraphDelta = &delta
	return nil
}

func (e *Engine) buildVectorOnly(ctx context.Context, opts BuildOptions, res *BuildResult) error {
	if e.vectorBuilder == nil || e.vectorStore == nil || e.embedder == nil {
		return errors.New("cks.Build: vector subsystem not initialized")
	}

	hasDocsInput := strings.TrimSpace(opts.DocsRoot) != "" || (!opts.FromGraph && strings.TrimSpace(opts.SrcRoot) != "")
	if !opts.FromGraph && !hasDocsInput {
		return errors.New("cks.Build: ModeVectorOnly requires FromGraph, DocsRoot, or SrcRoot")
	}

	if opts.FromGraph {
		if e.graphStore == nil {
			return errors.New("cks.Build: FromGraph requires a GraphStore/GraphReader")
		}
		viewGen, err := e.graphStore.ActiveViewGen()
		if err != nil {
			return fmt.Errorf("cks.Build: active view_gen: %w", err)
		}
		if viewGen <= 0 {
			return errors.New("cks.Build: FromGraph requested but no active graph view_gen exists")
		}
		vRep, err := e.vectorBuilder.ProjectFromGraph(ctx, viewGen)
		if err != nil {
			return fmt.Errorf("cks.Build: project vectors from graph: %w", err)
		}
		res.ViewGen = viewGen
		res.VectorReport = &vRep
	}

	if err := e.ingestConfiguredDocs(ctx, opts, res); err != nil {
		return err
	}
	return nil
}

func (e *Engine) buildHybrid(ctx context.Context, opts BuildOptions, res *BuildResult) error {
	if e.graphBuilder == nil || e.vectorBuilder == nil {
		return errors.New("cks.Build: hybrid builders not initialized")
	}
	gRep, gDelta, err := e.runGraphBuild(ctx, opts)
	if err != nil {
		return err
	}
	res.ViewGen = gRep.ViewGen
	res.GraphReport = &gRep
	res.GraphDelta = &gDelta

	var vRep vector.ProjectReport
	if opts.Incremental && !gDelta.IsCold {
		vRep, err = e.vectorBuilder.ProjectDelta(ctx, gDelta, spi.DocDelta{}, spi.GitDelta{})
	} else {
		vRep, err = e.vectorBuilder.ProjectFromGraph(ctx, gRep.ViewGen)
	}
	if err != nil {
		return fmt.Errorf("cks.Build: project vectors: %w", err)
	}
	res.VectorReport = &vRep

	if strings.TrimSpace(opts.DocsRoot) != "" {
		indexed, quarantined, err := e.ingestDocsDir(ctx, opts.DocsRoot)
		if err != nil {
			return err
		}
		res.DocsIndexed += indexed
		res.DocsQuarantined += quarantined
	}
	return nil
}

func (e *Engine) runGraphBuild(ctx context.Context, opts BuildOptions) (graph.BuildReport, spi.GraphDelta, error) {
	var scopeOverride []spi.BuildScope
	if opts.Scope != nil {
		scopeOverride = []spi.BuildScope{*opts.Scope}
	} else if e.registry != nil && strings.TrimSpace(opts.SrcRoot) != "" {
		resolved, err := scope.NewResolver(e.registry).Resolve(ctx, opts.SrcRoot, scope.ResolveOptions{})
		if err != nil {
			return graph.BuildReport{}, spi.GraphDelta{}, fmt.Errorf("cks.Build: resolve build scope: %w", err)
		}
		scopeOverride = []spi.BuildScope{resolved}
	}
	if opts.Incremental {
		return e.graphBuilder.SyncIncremental(ctx, opts.SrcRoot, scopeOverride...)
	}
	return e.graphBuilder.BuildCold(ctx, opts.SrcRoot, scopeOverride...)
}

func (e *Engine) ingestConfiguredDocs(ctx context.Context, opts BuildOptions, res *BuildResult) error {
	docsRoot := strings.TrimSpace(opts.DocsRoot)
	srcRoot := strings.TrimSpace(opts.SrcRoot)

	var dirs []string
	if docsRoot != "" {
		dirs = append(dirs, docsRoot)
	}
	if !opts.FromGraph && srcRoot != "" {
		if docsRoot == "" || cleanAbs(srcRoot) != cleanAbs(docsRoot) {
			dirs = append(dirs, srcRoot)
		}
	}
	for _, dir := range dirs {
		indexed, quarantined, err := e.ingestDocsDir(ctx, dir)
		if err != nil {
			return err
		}
		res.DocsIndexed += indexed
		res.DocsQuarantined += quarantined
	}
	return nil
}

func (e *Engine) ingestDocsDir(ctx context.Context, root string) (indexed int, quarantined int, err error) {
	absRoot, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return 0, 0, fmt.Errorf("cks.Build: resolve docs root %q: %w", root, err)
	}
	if resolved, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
		absRoot = resolved
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return 0, 0, fmt.Errorf("cks.Build: stat docs root %q: %w", absRoot, err)
	}
	if !info.IsDir() {
		return 0, 0, fmt.Errorf("cks.Build: docs root %q is not a directory", absRoot)
	}

	var docPaths []string
	err = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if safefs.IsSymlinkDirEntry(d) {
			return nil
		}
		relFS, relErr := filepath.Rel(absRoot, p)
		if relErr != nil {
			return relErr
		}
		rel := filepath.ToSlash(relFS)
		if d.IsDir() {
			if p != absRoot && (strings.HasPrefix(d.Name(), ".") || scope.IsArchiveOrIgnoredPath(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		if scope.IsArchiveOrIgnoredPath(rel) {
			return nil
		}
		if isSupportedDocExt(filepath.Ext(d.Name())) {
			docPaths = append(docPaths, p)
		}
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("cks.Build: walk docs root %q: %w", absRoot, err)
	}
	sort.Strings(docPaths)
	if len(docPaths) == 0 {
		return 0, 0, nil
	}

	nowUnix := time.Now().UTC().Unix()
	var allChunks []model.VectorChunk
	touchedPaths := make([]string, 0, len(docPaths))

	for _, fullPath := range docPaths {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		relFS, relErr := filepath.Rel(absRoot, fullPath)
		if relErr != nil {
			continue
		}
		relPath := filepath.ToSlash(relFS)
		raw, rErr := safefs.ReadRegularFileUnderRoot(absRoot, relPath, safefs.DefaultMaxSourceFileBytes)
		if rErr != nil {
			if errors.Is(rErr, safefs.ErrFileTooLarge) || errors.Is(rErr, safefs.ErrSymlinkOrNonRegular) || errors.Is(rErr, safefs.ErrPathEscape) {
				slog.Warn("cks.Build: skipped unsafe or oversized doc", "path", relPath, "error", rErr)
				continue
			}
			return 0, 0, fmt.Errorf("cks.Build: read doc %q: %w", fullPath, rErr)
		}
		touchedPaths = append(touchedPaths, relPath)

		chunks, docIndexed, docQuarantined := e.prepareDocChunks(relPath, string(raw), nowUnix)
		indexed += docIndexed
		quarantined += docQuarantined
		allChunks = append(allChunks, chunks...)
	}

	if err := e.embedCleanDocChunks(ctx, allChunks); err != nil {
		return 0, 0, err
	}

	for _, relPath := range touchedPaths {
		if _, err := e.vectorStore.DeleteVectorChunksByPath(relPath); err != nil {
			return 0, 0, fmt.Errorf("cks.Build: clear prior chunks for %q: %w", relPath, err)
		}
	}
	if len(allChunks) > 0 {
		if err := e.vectorStore.InsertVectorChunks(allChunks); err != nil {
			return 0, 0, fmt.Errorf("cks.Build: insert doc chunks: %w", err)
		}
	}
	if err := e.vectorStore.RebuildVectorChunksFTS(); err != nil {
		return 0, 0, fmt.Errorf("cks.Build: rebuild vector FTS: %w", err)
	}
	if e.vectorBuilder != nil {
		e.vectorBuilder.InvalidateSlab()
	}
	return indexed, quarantined, nil
}

func (e *Engine) prepareDocChunks(relPath, content string, nowUnix int64) (chunks []model.VectorChunk, indexed int, quarantined int) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil, 0, 0
	}

	docTitle := extractDocTitle(relPath, trimmed)
	sourceKind := inferDocSourceKind(relPath)
	lang := docLanguageFromExt(filepath.Ext(relPath))
	parts := splitDocContent(trimmed, maxDocChunkBytes)

	chunks = make([]model.VectorChunk, 0, len(parts))
	docBlocked := false

	for idx, body := range parts {
		chunkID := "doc:" + relPath
		if len(parts) > 1 {
			chunkID = chunkID + "#" + strconv.Itoa(idx)
		}
		sum := sha256.Sum256([]byte(body))
		bodyHash := hex.EncodeToString(sum[:])

		scanRes := e.sanitizer.ScanFields(docTitle, relPath, body)
		isBlocked := scanRes.Blocked || scanRes.HasControlSpoofing

		authorType := string(sanitizer.TrustDeterministicUnreviewed)
		driftStatus := "fresh"
		if isBlocked {
			authorType = string(sanitizer.TrustQuarantinedUntrusted)
			driftStatus = string(sanitizer.TrustQuarantinedUntrusted)
			docBlocked = true
		}

		ch := model.VectorChunk{
			ChunkID:        chunkID,
			SourceKind:     sourceKind,
			Language:       lang,
			Title:          docTitle,
			BodyText:       body,
			Verified:       false, // Standalone ingested docs are NEVER auto-verified.
			CreatedAt:      nowUnix,
			EmbedModel:     e.embedder.ModelName(),
			Dims:           e.embedder.Dims(),
			ContextPrefix:  fmt.Sprintf("[%s | %s | %s]", relPath, sourceKind, docTitle),
			SourcePath:     relPath,
			ValidFrom:      nowUnix,
			RecordedAt:     nowUnix,
			AuthorType:     authorType,
			RationaleSlot:  "summary",
			LinkedCodeHash: bodyHash,
			DriftStatus:    driftStatus,
		}
		chunks = append(chunks, ch)
	}

	if docBlocked {
		quarantined = 1
	} else {
		indexed = 1
	}
	return chunks, indexed, quarantined
}

func (e *Engine) embedCleanDocChunks(ctx context.Context, chunks []model.VectorChunk) error {
	var cleanIdx []int
	var cleanTexts []string
	for i, ch := range chunks {
		if ch.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) ||
			ch.AuthorType == string(sanitizer.TrustQuarantinedUntrusted) {
			continue
		}
		cleanIdx = append(cleanIdx, i)
		cleanTexts = append(cleanTexts, strings.TrimSpace(ch.Title+"\n"+ch.BodyText))
	}

	for start := 0; start < len(cleanTexts); start += embedBatchSize {
		end := min(start+embedBatchSize, len(cleanTexts))
		vecs, err := e.embedder.EmbedBatch(ctx, cleanTexts[start:end])
		if err != nil {
			return fmt.Errorf("cks.Build: embed doc batch: %w", err)
		}
		if len(vecs) != end-start {
			return fmt.Errorf("cks.Build: embed batch returned %d vectors for %d inputs", len(vecs), end-start)
		}
		for j, vec := range vecs {
			idx := cleanIdx[start+j]
			chunks[idx].VecF32 = vec
			chunks[idx].Dims = len(vec)
			chunks[idx].EmbedModel = e.embedder.ModelName()
			chunks[idx].VecInt8, chunks[idx].VecScale = vector.QuantizeINT8(vec)
		}
	}
	return nil
}

// Status reports the current graph and vector metrics for the Engine.
// It operates cleanly even when ViewGen == 0 in standalone ckv mode.
func (e *Engine) Status(ctx context.Context) (WorkspaceStatus, error) {
	if e == nil {
		return WorkspaceStatus{}, errors.New("cks.Status: nil Engine")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return WorkspaceStatus{}, err
		}
	}

	st := WorkspaceStatus{Mode: e.mode}

	if e.graphStore != nil {
		viewGen, err := e.graphStore.ActiveViewGen()
		if err != nil {
			return WorkspaceStatus{}, fmt.Errorf("cks.Status: active view_gen: %w", err)
		}
		st.ViewGen = viewGen
		if viewGen > 0 {
			gs, err := e.graphStore.Stats(viewGen)
			if err != nil {
				return WorkspaceStatus{}, fmt.Errorf("cks.Status: graph stats: %w", err)
			}
			st.Symbols = gs.Symbols
			st.Edges = gs.Edges
		}
	}

	if e.caps.VectorEnabled && e.vectorStore != nil {
		embedModel, dims, totalChunks, err := e.vectorStore.DetectVectorEmbedConfig()
		if err != nil {
			return WorkspaceStatus{}, fmt.Errorf("cks.Status: vector embed config: %w", err)
		}
		st.VectorChunks = int(totalChunks)
		st.EmbedModel = embedModel
		st.EmbedDim = dims
		if st.EmbedModel == "" && e.embedder != nil {
			st.EmbedModel = e.embedder.ModelName()
		}
		if st.EmbedDim == 0 && e.embedder != nil {
			st.EmbedDim = e.embedder.Dims()
		}
	}

	return st, nil
}

func isSupportedDocExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".md", ".markdown", ".txt", ".rst", ".adoc":
		return true
	default:
		return false
	}
}

func docLanguageFromExt(ext string) string {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".md", ".markdown":
		return "markdown"
	case ".rst":
		return "rst"
	case ".adoc":
		return "asciidoc"
	default:
		return "text"
	}
}

func inferDocSourceKind(relPath string) string {
	lower := strings.ToLower(relPath)
	switch {
	case strings.Contains(lower, "adr"):
		return "adr"
	case strings.Contains(lower, "policy"):
		return "policy"
	case strings.Contains(lower, "incident"):
		return "incident"
	default:
		return "doc"
	}
}

func extractDocTitle(relPath, content string) string {
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			heading := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			if heading != "" {
				return heading
			}
		}
	}
	base := filepath.Base(relPath)
	ext := filepath.Ext(base)
	if stem := strings.TrimSuffix(base, ext); stem != "" {
		return stem
	}
	return relPath
}

func splitDocContent(text string, maxBytes int) []string {
	norm := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if len(norm) <= maxBytes {
		return []string{norm}
	}
	var out []string
	var buf strings.Builder
	flush := func() {
		if s := strings.TrimSpace(buf.String()); s != "" {
			out = append(out, s)
		}
		buf.Reset()
	}

	for _, para := range strings.Split(norm, "\n\n") {
		p := strings.TrimSpace(para)
		if p == "" {
			continue
		}
		if len(p) > maxBytes {
			flush()
			out = append(out, splitUTF8ByBytes(p, maxBytes)...)
			continue
		}
		if buf.Len() > 0 && buf.Len()+2+len(p) > maxBytes {
			flush()
		}
		if buf.Len() > 0 {
			buf.WriteString("\n\n")
		}
		buf.WriteString(p)
	}
	flush()
	if len(out) == 0 {
		return []string{norm}
	}
	return out
}

func splitUTF8ByBytes(s string, maxBytes int) []string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var out []string
	for len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			cut = maxBytes
		}
		out = append(out, strings.TrimSpace(s[:cut]))
		s = strings.TrimSpace(s[cut:])
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

func cleanAbs(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}
