package ckvgolden

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	javafe "github.com/0xmhha/knowledge-system/internal/frontends/java"
	pyfe "github.com/0xmhha/knowledge-system/internal/frontends/python"
	rsfe "github.com/0xmhha/knowledge-system/internal/frontends/rust"
	tsfe "github.com/0xmhha/knowledge-system/internal/frontends/typescript"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
)

// BuiltWorkspace holds the materialized 5-domain synthetic repository,
// compiled v2 graph metadata, and artifact-to-symbol mappings.
type BuiltWorkspace struct {
	RootDir            string
	DBPath             string
	ViewGen            int64
	Scope              spi.BuildScope
	ArtifactFiles      map[string]string
	ArtifactContents   map[string]string
	ArtifactMeta       map[string]ManifestArtifact
	CommitSHAs         map[string]string
	Symbols            []model.Symbol
	DatasetToCanonical map[string]string
	CanonicalToDataset map[string]string
	CanonicalToPK      map[string]int64
	PKToCanonical      map[int64]string
}

type syntheticFileSpec struct {
	relPath string
	content string
}

// BuildSyntheticWorkspace materializes all 5 synthetic domains (ledgerpay/Go,
// tenantguard/TypeScript, edgeflux/Rust, medischedule/Python, stockpulse/Java),
// ADRs, incidents, policies, PR discussions, and a real git repository with
// timestamped commits matching the 45 corpus_manifest artifacts.
func BuildSyntheticWorkspace(rootDir string, ds *Dataset) (*BuiltWorkspace, error) {
	if ds == nil {
		return nil, fmt.Errorf("BuildSyntheticWorkspace: nil dataset")
	}
	if rootDir == "" {
		return nil, fmt.Errorf("BuildSyntheticWorkspace: empty rootDir")
	}
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, fmt.Errorf("create workspace root %s: %w", rootDir, err)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("abs rootDir: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	ws := &BuiltWorkspace{
		RootDir:            absRoot,
		ArtifactFiles:      make(map[string]string, len(ds.CorpusManifest)),
		ArtifactContents:   make(map[string]string, len(ds.CorpusManifest)),
		ArtifactMeta:       make(map[string]ManifestArtifact, len(ds.CorpusManifest)),
		CommitSHAs:         make(map[string]string),
		DatasetToCanonical: make(map[string]string),
		CanonicalToDataset: make(map[string]string),
		CanonicalToPK:      make(map[string]int64),
		PKToCanonical:      make(map[int64]string),
	}

	for _, a := range ds.CorpusManifest {
		ws.ArtifactMeta[a.ArtifactID] = a
	}

	// 1. Write synthetic source code, build manifests, ADRs, policies, incidents, and PR docs.
	files := buildSyntheticFiles(ds)
	for _, f := range files {
		full := filepath.Join(absRoot, filepath.FromSlash(f.relPath))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(f.content), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", full, err)
		}
	}

	// Map file-backed artifacts and PR artifacts.
	fileByPath := make(map[string]string, len(files))
	for _, f := range files {
		fileByPath[filepath.ToSlash(f.relPath)] = f.content
	}
	for _, a := range ds.CorpusManifest {
		switch a.SourceKind {
		case "code", "adr", "incident", "policy":
			rel := filepath.ToSlash(a.Path)
			ws.ArtifactFiles[a.ArtifactID] = rel
			ws.ArtifactContents[a.ArtifactID] = fileByPath[rel]
		case "pr":
			rel := prDocRelPath(a)
			ws.ArtifactFiles[a.ArtifactID] = rel
			ws.ArtifactContents[a.ArtifactID] = fileByPath[rel]
		}
	}

	// 2. Initialize real git repository and record timestamped commits matching commit:* artifacts.
	if err := initGitHistory(absRoot, ds, ws); err != nil {
		return nil, err
	}

	return ws, nil
}

// BuildV2GraphDB executes merge.NewOrchestrator over the 5 synthetic domains
// using the real Go, TypeScript, Rust, Python, and Java frontends so graph_v2.db
// contains real symbols, edges, symbol_fts, and reach_index rows.
func BuildV2GraphDB(ctx context.Context, ws *BuiltWorkspace, dbPath string) (*sqlite.Store, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ws == nil {
		return nil, fmt.Errorf("BuildV2GraphDB: nil workspace")
	}
	if dbPath == "" {
		return nil, fmt.Errorf("BuildV2GraphDB: empty dbPath")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}

	reg := newMultiDomainRegistry()
	scope := buildSyntheticScope(ws.RootDir)
	ws.Scope = scope

	store, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open graph db %s: %w", dbPath, err)
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("migrate graph db: %w", err)
	}

	orch := merge.NewOrchestrator(store, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("BuildCold graph_v2.db: %w", err)
	}

	ws.DBPath = dbPath
	ws.ViewGen = rep.ViewGen

	if err := refreshWorkspaceSymbolIndex(store, ws, rep.ViewGen); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// LoadManifestChunks populates vector_chunks and chunk_symbol_links for all
// corpus_manifest artifacts, resolving linked_symbols against graph_v2.db and
// storing full Wave V1/V2 v2.5 metadata directly in SQLite vector_chunks.
func LoadManifestChunks(ctx context.Context, store *sqlite.Store, bridge *vector.Bridge, ws *BuiltWorkspace, ds *Dataset) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if store == nil || bridge == nil || ws == nil || ds == nil {
		return fmt.Errorf("LoadManifestChunks: store, bridge, ws, and ds must be non-nil")
	}

	symFileByCanon := buildSymbolFileMap(ws.Symbols)
	fileHashCache := make(map[string]string)

	texts := make([]string, len(ds.CorpusManifest))
	titles := make([]string, len(ds.CorpusManifest))
	prefixes := make([]string, len(ds.CorpusManifest))
	bodies := make([]string, len(ds.CorpusManifest))
	for i, a := range ds.CorpusManifest {
		bodies[i] = buildArtifactChunkBody(ws, a)
		titles[i] = fmt.Sprintf("[%s/%s] %s", a.Domain, a.SourceKind, a.Path)
		prefixes[i] = buildArtifactContextPrefix(a)
		texts[i] = strings.TrimSpace(titles[i] + "\n" + prefixes[i] + "\n" + bodies[i])
	}
	vecs, err := bridge.Embedder().EmbedBatch(ctx, texts)
	if err != nil {
		return fmt.Errorf("batch embed manifest chunks: %w", err)
	}
	if len(vecs) != len(ds.CorpusManifest) {
		return fmt.Errorf("batch embed count mismatch: got %d want %d", len(vecs), len(ds.CorpusManifest))
	}

	for i, a := range ds.CorpusManifest {
		ws.ArtifactMeta[a.ArtifactID] = a

		verified := a.SupersededBy == nil && (a.SourceKind == "adr" || a.SourceKind == "policy" || a.SourceKind == "pr" || a.SourceKind == "code" || a.SourceKind == "incident")

		validFrom := a.ValidFromUnix
		if validFrom == 0 {
			validFrom = a.CreatedAtUnix
		}
		var validUntil *int64
		if a.ValidUntilUnix != 0 {
			v := a.ValidUntilUnix
			validUntil = &v
		}
		var supersededBy string
		if a.SupersededBy != nil {
			supersededBy = *a.SupersededBy
		}
		driftStatus := "fresh"
		if supersededBy != "" {
			driftStatus = "superseded"
		}

		role := linkRoleForSourceKind(a.SourceKind)
		var links []model.ChunkSymbolLink
		var canonIDs []string
		seenSym := make(map[string]bool)
		for _, symName := range a.LinkedSymbols {
			canonicalID, ok := ws.ResolveDatasetSymbol(symName, a.Domain)
			if !ok {
				return fmt.Errorf("LoadManifestChunks: artifact %s failed to resolve linked_symbol %q in graph_v2.db", a.ArtifactID, symName)
			}
			if seenSym[canonicalID] {
				continue
			}
			seenSym[canonicalID] = true
			canonIDs = append(canonIDs, canonicalID)
			links = append(links, model.ChunkSymbolLink{
				ChunkID:    a.ArtifactID,
				SymbolID:   canonicalID,
				Role:       role,
				Weight:     1.0,
				Provenance: "deterministic",
			})
		}

		linkedCodeHash := computeLinkedCodeHash(ws, symFileByCanon, fileHashCache, a, canonIDs)

		chunk := model.VectorChunk{
			ChunkID:        a.ArtifactID,
			SourceKind:     a.SourceKind,
			Language:       a.Language,
			Title:          titles[i],
			BodyText:       bodies[i],
			Verified:       verified,
			CreatedAt:      a.CreatedAtUnix,
			EmbedModel:     bridge.Embedder().ModelName(),
			Dims:           len(vecs[i]),
			VecF32:         vecs[i],
			ContextPrefix:  prefixes[i],
			SourcePath:     a.Path,
			CommitSHA:      ws.CommitSHAs[a.ArtifactID],
			ValidFrom:      validFrom,
			ValidUntil:     validUntil,
			SupersededBy:   supersededBy,
			RecordedAt:     a.CreatedAtUnix,
			AuthorType:     authorTypeForSourceKind(a.SourceKind),
			RationaleSlot:  rationaleSlotForSourceKind(a.SourceKind),
			LinkedCodeHash: linkedCodeHash,
			DriftStatus:    driftStatus,
		}

		if err := bridge.IndexChunk(ctx, chunk, links); err != nil {
			return fmt.Errorf("index manifest chunk %s: %w", a.ArtifactID, err)
		}

		// Also populate 3NF change_requests & symbol_changes for commit/pr artifacts.
		if a.SourceKind == "commit" || a.SourceKind == "pr" {
			intentSrc := "commit_msg"
			if a.SourceKind == "pr" {
				intentSrc = "pr"
			}
			cr := model.ChangeRequest{
				CRID:          a.Path,
				Repo:          a.Domain,
				Title:         a.ArtifactID,
				IntentSummary: a.SummarySpec,
				IntentSource:  intentSrc,
				AuthorRole:    "maintainer",
				CommittedAt:   a.CreatedAtUnix,
			}
			if err := store.InsertChangeRequests([]model.ChangeRequest{cr}); err != nil {
				return fmt.Errorf("insert change_request %s: %w", a.Path, err)
			}
			var changes []model.SymbolChange
			for symID := range seenSym {
				changes = append(changes, model.SymbolChange{
					SymbolID:   symID,
					CRID:       a.Path,
					ChangeKind: "modified",
					LinesDelta: 12,
				})
			}
			if err := store.InsertSymbolChanges(changes); err != nil {
				return fmt.Errorf("insert symbol_changes %s: %w", a.Path, err)
			}
		}
	}

	return nil
}

// ResolveDatasetSymbol resolves a dataset symbol identifier (e.g.
// "settlement.ProcessRefund", "ringbuf::BoundedRing::push_frame") to its
// canonical SymbolID in graph_v2.db.
func (ws *BuiltWorkspace) ResolveDatasetSymbol(datasetSym, domain string) (string, bool) {
	if ws == nil {
		return "", false
	}
	if cid, ok := ws.DatasetToCanonical[datasetSym]; ok {
		return cid, true
	}

	wantLang := domainLanguage(domain)
	parts := splitSymbolSegments(datasetSym)
	if len(parts) == 0 {
		return "", false
	}
	simple := parts[len(parts)-1]

	type candidate struct {
		sym   model.Symbol
		score int
	}
	var cands []candidate
	for _, s := range ws.Symbols {
		if s.Layer != model.LayerProduction || s.Kind == "file" || s.Kind == "module" {
			continue
		}
		if wantLang != "" && s.Language != wantLang {
			continue
		}
		if !strings.EqualFold(s.SimpleName, simple) && !strings.EqualFold(s.Name, simple) {
			continue
		}
		score := 1
		if domain != "" && strings.Contains(strings.ToLower(s.FilePath), strings.ToLower(domain)+"/") {
			score += 5
		}
		haystack := strings.ToLower(s.SymbolID + "|" + s.QualifiedName + "|" + s.FilePath)
		for _, seg := range parts[:len(parts)-1] {
			if strings.Contains(haystack, strings.ToLower(seg)) {
				score += 3
			}
		}
		if s.Kind == "callable" {
			score += 2
		}
		cands = append(cands, candidate{sym: s, score: score})
	}
	if len(cands) == 0 {
		return "", false
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].sym.SymbolID < cands[j].sym.SymbolID
	})
	best := cands[0].sym.SymbolID
	ws.DatasetToCanonical[datasetSym] = best
	ws.CanonicalToDataset[best] = datasetSym
	return best, true
}

func refreshWorkspaceSymbolIndex(store *sqlite.Store, ws *BuiltWorkspace, viewGen int64) error {
	rows, err := store.DB().Query(`SELECT s.sym_pk, s.view_gen, s.symbol_id, s.language, s.kind, s.lang_kind, s.sub_kind,
		s.name, s.simple_name, s.qualified_name, COALESCE(s.file_id, 0), COALESCE(fb.file_path, ''),
		s.start_line, s.end_line, s.start_byte, s.end_byte, s.layer, s.config_mask,
		s.visibility, s.signature, s.doc_summary, s.search_tokens, s.provenance,
		s.in_degree, s.out_degree, s.authority, s.hub, s.is_reachable, COALESCE(s.attrs_json, '')
		FROM symbols s LEFT JOIN file_blobs fb ON fb.file_id = s.file_id
		WHERE s.view_gen = ?`, viewGen)
	if err != nil {
		return fmt.Errorf("load symbols for view_gen %d: %w", viewGen, err)
	}
	defer func() { _ = rows.Close() }()

	ws.Symbols = nil
	ws.CanonicalToPK = make(map[string]int64)
	ws.PKToCanonical = make(map[int64]string)
	for rows.Next() {
		var sym model.Symbol
		var layer string
		var prov, reach int
		if err := rows.Scan(
			&sym.SymPK, &sym.ViewGen, &sym.SymbolID, &sym.Language, &sym.Kind, &sym.LangKind, &sym.SubKind,
			&sym.Name, &sym.SimpleName, &sym.QualifiedName, &sym.FileID, &sym.FilePath,
			&sym.StartLine, &sym.EndLine, &sym.StartByte, &sym.EndByte, &layer, &sym.ConfigMask,
			&sym.Visibility, &sym.Signature, &sym.DocSummary, &sym.SearchTokens, &prov,
			&sym.InDegree, &sym.OutDegree, &sym.Authority, &sym.Hub, &reach, &sym.AttrsJSON,
		); err != nil {
			return fmt.Errorf("scan symbol: %w", err)
		}
		sym.Layer = model.Layer(layer)
		sym.Provenance = model.ProvenanceTier(prov)
		sym.IsReachable = reach != 0
		ws.Symbols = append(ws.Symbols, sym)
		ws.CanonicalToPK[sym.SymbolID] = sym.SymPK
		ws.PKToCanonical[sym.SymPK] = sym.SymbolID
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate symbols: %w", err)
	}

	// Pre-populate dataset <-> canonical symbol mappings from all manifest artifacts.
	for _, a := range ws.ArtifactMeta {
		for _, symName := range a.LinkedSymbols {
			_, _ = ws.ResolveDatasetSymbol(symName, a.Domain)
		}
	}
	return nil
}

func newMultiDomainRegistry() *spi.Registry {
	reg := spi.NewRegistry()
	for _, fe := range []spi.LanguageFrontend{
		gofe.NewFrontend(),
		tsfe.NewFrontend(),
		rsfe.NewFrontend(),
		pyfe.NewFrontend(),
		javafe.NewFrontend(),
	} {
		reg.RegisterFrontend(fe)
		if oda, ok := fe.(spi.OnDemandAnalyzer); ok {
			reg.RegisterAnalyzer(oda)
		}
	}
	return reg
}

func buildSyntheticScope(rootDir string) spi.BuildScope {
	type fileSpec struct {
		rel  string
		lang string
		pkg  string
	}
	specs := []fileSpec{
		// ledgerpay (Go)
		{rel: "ledgerpay/internal/idempotency/store.go", lang: identity.LangGo, pkg: "example.com/ckvgolden/ledgerpay/internal/idempotency"},
		{rel: "ledgerpay/internal/settlement/refund.go", lang: identity.LangGo, pkg: "example.com/ckvgolden/ledgerpay/internal/settlement"},
		{rel: "ledgerpay/internal/fx/quote.go", lang: identity.LangGo, pkg: "example.com/ckvgolden/ledgerpay/internal/fx"},
		// tenantguard (TypeScript)
		{rel: "tenantguard/src/auth/pkceVerifier.ts", lang: identity.LangTS, pkg: "tenantguard/src/auth"},
		{rel: "tenantguard/src/rbac/policyEvaluator.ts", lang: identity.LangTS, pkg: "tenantguard/src/rbac"},
		{rel: "tenantguard/src/session/revocationCache.ts", lang: identity.LangTS, pkg: "tenantguard/src/session"},
		// edgeflux (Rust)
		{rel: "edgeflux/crates/ringbuf/src/bounded_queue.rs", lang: identity.LangRust, pkg: "ringbuf::bounded_queue"},
		{rel: "edgeflux/crates/rules/src/alert_engine.rs", lang: identity.LangRust, pkg: "rules::alert_engine"},
		{rel: "edgeflux/crates/ingest/src/mqtt_decoder.rs", lang: identity.LangRust, pkg: "ingest::mqtt_decoder"},
		// medischedule (Python)
		{rel: "medischedule/app/audit/hipaa_logger.py", lang: identity.LangPython, pkg: "medischedule.app.audit.hipaa_logger"},
		{rel: "medischedule/app/scheduling/slot_allocator.py", lang: identity.LangPython, pkg: "medischedule.app.scheduling.slot_allocator"},
		{rel: "medischedule/app/consent/patient_gate.py", lang: identity.LangPython, pkg: "medischedule.app.consent.patient_gate"},
		// stockpulse (Java)
		{rel: "stockpulse/src/main/java/com/stockpulse/reservation/FencingLockManager.java", lang: identity.LangJava, pkg: "com.stockpulse.reservation"},
		{rel: "stockpulse/src/main/java/com/stockpulse/inventory/StockLedgerService.java", lang: identity.LangJava, pkg: "com.stockpulse.inventory"},
		{rel: "stockpulse/src/main/java/com/stockpulse/fulfillment/WaveDispatcher.java", lang: identity.LangJava, pkg: "com.stockpulse.fulfillment"},
	}

	files := make([]spi.ScopedFile, 0, len(specs))
	for _, sp := range specs {
		files = append(files, spi.ScopedFile{
			Path:     sp.rel,
			AbsPath:  filepath.Join(rootDir, filepath.FromSlash(sp.rel)),
			Language: sp.lang,
			Package:  sp.pkg,
			Layer:    model.LayerProduction,
		})
	}
	return spi.BuildScope{
		Root:        rootDir,
		BuildSystem: "multi",
		ConfigID:    "ckvgolden-multi",
		Files:       files,
	}
}

func buildArtifactChunkBody(ws *BuiltWorkspace, a ManifestArtifact) string {
	var b strings.Builder
	b.WriteString(a.SummarySpec)
	b.WriteString("\nDomain: ")
	b.WriteString(a.Domain)
	b.WriteString("\nPath: ")
	b.WriteString(a.Path)
	if len(a.LinkedSymbols) > 0 {
		b.WriteString("\nSymbols: ")
		b.WriteString(strings.Join(a.LinkedSymbols, ", "))
	}
	if content := ws.ArtifactContents[a.ArtifactID]; content != "" {
		// Keep body concise (<3000 chars) so all embedders stay well within context limits.
		if len(content) > 2200 {
			content = content[:2200]
		}
		b.WriteString("\n---\n")
		b.WriteString(content)
	}
	return b.String()
}

func buildArtifactContextPrefix(a ManifestArtifact) string {
	var b strings.Builder
	b.WriteString("domain: ")
	b.WriteString(a.Domain)
	b.WriteString(" | path: ")
	b.WriteString(a.Path)
	if len(a.LinkedSymbols) > 0 {
		b.WriteString(" | symbols: ")
		b.WriteString(strings.Join(a.LinkedSymbols, ", "))
	}
	return b.String()
}

func authorTypeForSourceKind(kind string) string {
	switch kind {
	case "adr", "policy", "incident", "pr":
		return "human_verified"
	case "code", "commit":
		return "deterministic"
	default:
		return "deterministic"
	}
}

func rationaleSlotForSourceKind(kind string) string {
	switch kind {
	case "incident":
		return "incident"
	case "adr", "policy", "invariant":
		return "constraint"
	case "pr", "commit":
		return "goal"
	case "code":
		return "summary"
	default:
		return ""
	}
}

func buildSymbolFileMap(symbols []model.Symbol) map[string]string {
	m := make(map[string]string, len(symbols))
	for _, s := range symbols {
		if s.SymbolID != "" && s.FilePath != "" {
			m[s.SymbolID] = filepath.ToSlash(s.FilePath)
		}
	}
	return m
}

func computeLinkedCodeHash(
	ws *BuiltWorkspace,
	symFileByCanon map[string]string,
	fileHashCache map[string]string,
	a ManifestArtifact,
	canonIDs []string,
) string {
	hashRelFile := func(rel string) string {
		rel = filepath.ToSlash(rel)
		if rel == "" {
			return ""
		}
		if h, ok := fileHashCache[rel]; ok {
			return h
		}
		full := filepath.Join(ws.RootDir, filepath.FromSlash(rel))
		raw, err := os.ReadFile(full)
		if err != nil {
			return ""
		}
		h := sha256Hex(raw)
		fileHashCache[rel] = h
		return h
	}

	if a.SourceKind == "code" {
		if h := hashRelFile(a.Path); h != "" {
			return h
		}
	}
	for _, cid := range canonIDs {
		if fp := symFileByCanon[cid]; fp != "" {
			if h := hashRelFile(fp); h != "" {
				return h
			}
		}
	}
	return ""
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func linkRoleForSourceKind(kind string) string {
	switch kind {
	case "code":
		return "defines"
	case "commit":
		return "changes"
	case "adr", "pr", "incident", "policy":
		return "constrains"
	default:
		return "describes"
	}
}

func domainLanguage(domain string) string {
	switch domain {
	case "ledgerpay":
		return identity.LangGo
	case "tenantguard":
		return identity.LangTS
	case "edgeflux":
		return identity.LangRust
	case "medischedule":
		return identity.LangPython
	case "stockpulse":
		return identity.LangJava
	default:
		return ""
	}
}

func splitSymbolSegments(sym string) []string {
	return strings.FieldsFunc(sym, func(r rune) bool {
		return r == '.' || r == ':'
	})
}

func prDocRelPath(a ManifestArtifact) string {
	idClean := strings.ReplaceAll(a.ArtifactID, "/", "_")
	return fmt.Sprintf("%s/docs/prs/%s.md", a.Domain, idClean)
}

func initGitHistory(rootDir string, ds *Dataset, ws *BuiltWorkspace) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git binary required for BuildSyntheticWorkspace: %w", err)
	}
	if err := runGit(rootDir, nil, "init"); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if err := runGit(rootDir, nil, "config", "user.name", "CKV Golden Builder"); err != nil {
		return fmt.Errorf("git config user.name: %w", err)
	}
	if err := runGit(rootDir, nil, "config", "user.email", "ckvgolden@example.com"); err != nil {
		return fmt.Errorf("git config user.email: %w", err)
	}
	if err := runGit(rootDir, nil, "add", "."); err != nil {
		return fmt.Errorf("git add base tree: %w", err)
	}
	baseEnv := gitTimestampEnv(1736800000)
	if err := runGit(rootDir, baseEnv, "commit", "-m", "chore: initialize synthetic multi-domain baseline"); err != nil {
		return fmt.Errorf("git base commit: %w", err)
	}

	var commits []ManifestArtifact
	for _, a := range ds.CorpusManifest {
		if a.SourceKind == "commit" {
			commits = append(commits, a)
		}
	}
	sort.Slice(commits, func(i, j int) bool {
		if commits[i].CreatedAtUnix != commits[j].CreatedAtUnix {
			return commits[i].CreatedAtUnix < commits[j].CreatedAtUnix
		}
		return commits[i].ArtifactID < commits[j].ArtifactID
	})

	for _, c := range commits {
		commitNoteRel := fmt.Sprintf("%s/docs/commits/%s.txt", c.Domain, c.ArtifactID)
		noteFull := filepath.Join(rootDir, filepath.FromSlash(commitNoteRel))
		if err := os.MkdirAll(filepath.Dir(noteFull), 0o755); err != nil {
			return err
		}
		noteBody := fmt.Sprintf("Commit: %s\nTimestamp: %d\nLinked-Symbols: %s\n\n%s\n",
			c.Path, c.CreatedAtUnix, strings.Join(c.LinkedSymbols, ", "), c.SummarySpec)
		if err := os.WriteFile(noteFull, []byte(noteBody), 0o644); err != nil {
			return err
		}
		if err := runGit(rootDir, nil, "add", commitNoteRel); err != nil {
			return fmt.Errorf("git add %s: %w", commitNoteRel, err)
		}
		msg := fmt.Sprintf("%s (%s)\n\n%s\n\nArtifact-ID: %s\nLinked-Symbols: %s",
			c.Path, c.Domain, c.SummarySpec, c.ArtifactID, strings.Join(c.LinkedSymbols, ", "))
		env := gitTimestampEnv(c.CreatedAtUnix)
		if err := runGit(rootDir, env, "commit", "-m", msg); err != nil {
			return fmt.Errorf("git commit %s: %w", c.ArtifactID, err)
		}
		shaOut, err := exec.Command("git", "-C", rootDir, "rev-parse", "HEAD").Output()
		if err != nil {
			return fmt.Errorf("git rev-parse %s: %w", c.ArtifactID, err)
		}
		ws.CommitSHAs[c.ArtifactID] = strings.TrimSpace(string(shaOut))
		ws.ArtifactFiles[c.ArtifactID] = commitNoteRel
		ws.ArtifactContents[c.ArtifactID] = msg
	}
	return nil
}

func gitTimestampEnv(unixSec int64) []string {
	ts := strconv.FormatInt(unixSec, 10) + " +0000"
	return []string{
		"GIT_AUTHOR_DATE=" + ts,
		"GIT_COMMITTER_DATE=" + ts,
	}
}

func runGit(dir string, extraEnv []string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func buildSyntheticFiles(ds *Dataset) []syntheticFileSpec {
	files := []syntheticFileSpec{
		{
			relPath: "go.mod",
			content: "module example.com/ckvgolden\n\ngo 1.21\n",
		},
		// --- Domain 1: ledgerpay (Go) ---
		{
			relPath: "ledgerpay/internal/idempotency/store.go",
			content: `package idempotency

import (
	"context"
	"sync"
)

// DefaultRetentionSeconds is 72 hours (259200s).
// RATIONALE: Partner clearing banks retry Friday-evening settlement webhooks
// on Monday morning; shortening TTL to 24h causes duplicate payouts.
const DefaultRetentionSeconds int64 = 72 * 3600

type Entry struct {
	Key       string
	ReceiptID string
	ExpiresAt int64
}

var (
	mu      sync.Mutex
	records = make(map[string]Entry)
)

// ReserveKey atomically reserves a unique idempotency key with a 72-hour TTL
// to survive weekend bank settlement retries and prevent duplicate payouts.
func ReserveKey(ctx context.Context, key string, nowUnix int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	mu.Lock()
	defer mu.Unlock()
	if existing, ok := records[key]; ok && existing.ExpiresAt > nowUnix {
		return false, nil
	}
	_, _ = PurgeExpiredKeys(ctx, nowUnix)
	records[key] = Entry{
		Key:       key,
		ExpiresAt: nowUnix + DefaultRetentionSeconds,
	}
	return true, nil
}

// CommitReceipt records the external gateway receipt for an existing key.
func CommitReceipt(ctx context.Context, key string, receiptID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	if entry, ok := records[key]; ok {
		entry.ReceiptID = receiptID
		records[key] = entry
	}
	return nil
}

// PurgeExpiredKeys removes idempotency records older than the 72h TTL window.
func PurgeExpiredKeys(ctx context.Context, nowUnix int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	purged := 0
	for k, v := range records {
		if v.ExpiresAt <= nowUnix {
			delete(records, k)
			purged++
		}
	}
	return purged, nil
}
`,
		},
		{
			relPath: "ledgerpay/internal/settlement/refund.go",
			content: `package settlement

import (
	"context"
	"errors"
	"sync"

	"example.com/ckvgolden/ledgerpay/internal/idempotency"
)

const maxRefundWindowSeconds int64 = 90 * 24 * 3600

var (
	acctMu      sync.Mutex
	acctLocks   = make(map[string]*sync.Mutex)
	ErrTooOld   = errors.New("refund exceeds 90-day window")
	ErrDuplicate = errors.New("duplicate refund idempotency key")
)

func getAccountLock(accountID string) *sync.Mutex {
	acctMu.Lock()
	defer acctMu.Unlock()
	m, ok := acctLocks[accountID]
	if !ok {
		m = &sync.Mutex{}
		acctLocks[accountID] = m
	}
	return m
}

// acquireAccountLocks sorts source and destination account IDs in canonical
// ascending order before mutex acquisition to prevent AB-BA deadlocks under
// concurrent bidirectional refunds.
func acquireAccountLocks(srcAccount, dstAccount string) func() {
	if srcAccount == dstAccount {
		m := getAccountLock(srcAccount)
		m.Lock()
		return m.Unlock
	}
	first, second := srcAccount, dstAccount
	if second < first {
		first, second = second, first
	}
	m1 := getAccountLock(first)
	m2 := getAccountLock(second)
	m1.Lock()
	m2.Lock()
	return func() {
		m2.Unlock()
		m1.Unlock()
	}
}

// validateRefundWindow enforces the 90-day refund eligibility window.
func validateRefundWindow(chargeUnix, nowUnix int64) error {
	if nowUnix-chargeUnix > maxRefundWindowSeconds {
		return ErrTooOld
	}
	return nil
}

// ProcessRefund settles a merchant refund.
// CONSTRAINT: idempotency.ReserveKey MUST execute BEFORE the outbound external
// gateway HTTP request; moving it after HTTP timeout causes duplicate refunds.
func ProcessRefund(ctx context.Context, srcAccount, dstAccount, idemKey string, chargeUnix, nowUnix int64) error {
	if err := validateRefundWindow(chargeUnix, nowUnix); err != nil {
		return err
	}
	unlock := acquireAccountLocks(srcAccount, dstAccount)
	defer unlock()

	ok, err := idempotency.ReserveKey(ctx, idemKey, nowUnix)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDuplicate
	}
	// Outbound payment gateway HTTP settlement call would occur here.
	return idempotency.CommitReceipt(ctx, idemKey, "gw-rcpt-ok")
}
`,
		},
		{
			relPath: "ledgerpay/internal/fx/quote.go",
			content: `package fx

import "errors"

var ErrZeroDenominator = errors.New("fx rate denominator must be positive")

// LockExchangeRate locks a settlement ledger FX ratio using exact integer numerator/denominator.
// INVARIANT: Never use IEEE-754 float64 in ledger arithmetic (ADR-007).
func LockExchangeRate(currency string, amountMinor, rateNum, rateDen int64) (int64, error) {
	if rateDen <= 0 {
		return 0, ErrZeroDenominator
	}
	return ConvertMinorUnits(amountMinor, currency, rateNum, rateDen), nil
}

// ConvertMinorUnits converts integer minor units using ISO-4217 exponents
// and half-even banker's rounding. Zero-decimal currencies (JPY, KRW) use scale 0.
func ConvertMinorUnits(amountMinor int64, currency string, rateNum, rateDen int64) int64 {
	if rateDen <= 0 {
		return 0
	}
	scale := int64(1)
	if currency == "JPY" || currency == "KRW" {
		scale = 1
	}
	num := amountMinor * rateNum * scale
	return applyRoundingHalfEven(num, rateDen)
}

// applyRoundingHalfEven performs deterministic IEEE round-half-to-even over int64.
func applyRoundingHalfEven(num, den int64) int64 {
	if den <= 0 {
		return 0
	}
	q := num / den
	rem := num % den
	if rem < 0 {
		rem = -rem
	}
	twiceRem := rem * 2
	if twiceRem > den || (twiceRem == den && q%2 != 0) {
		if num >= 0 {
			q++
		} else {
			q--
		}
	}
	return q
}
`,
		},
		{
			relPath: "ledgerpay/docs/adr/ADR-001-float-fx.md",
			content: `# ADR-001: IEEE-754 float64 FX Currency Conversion

- Status: Superseded
- Superseded-By: lp-adr-007 (ADR-007)
- Created-At-Unix: 1736899200
- Valid-Until-Unix: 1746057600

## Decision
Use IEEE-754 float64 currency conversion for simplicity in FX quotes.

## Historical Note
Later superseded after penny drift in KRW/JPY settlements.
`,
		},
		{
			relPath: "ledgerpay/docs/adr/ADR-007-integer-minor-units.md",
			content: `# ADR-007: Integer Minor Units and Half-Even Rounding

- Status: Active
- Supersedes: lp-adr-001 (ADR-001)
- Created-At-Unix: 1746057600

## Decision
Forbids float64 in ledger arithmetic; mandates int64 minor units with ISO-4217 currency exponents and half-even banker's rounding (ConvertMinorUnits, applyRoundingHalfEven).
Zero-decimal currencies (JPY, KRW) operate at scale 0 without floating-point penny drift.
`,
		},
		{
			relPath: "ledgerpay/docs/incidents/INC-2025-04-double-refund.md",
			content: `# INC-2025-04: Gateway 504 Retry Storm & Double Refund

- Created-At-Unix: 1744848000
- Affected Symbols: settlement.ProcessRefund, settlement.acquireAccountLocks, idempotency.ReserveKey

## Root Cause
Gateway 504 retry storm combined with opposite-order account mutexes caused AB-BA deadlock timeouts and double-refunded 142 merchants.

## Corrective Mandates
1. Sort account IDs in canonical ascending order in acquireAccountLocks.
2. Invoke idempotency.ReserveKey BEFORE outbound gateway HTTP call.
`,
		},

		// --- Domain 2: tenantguard (TypeScript) ---
		{
			relPath: "tenantguard/tsconfig.json",
			content: `{"compilerOptions":{"target":"ES2022","module":"commonjs","strict":true},"include":["src/**/*.ts"]}`,
		},
		{
			relPath: "tenantguard/src/auth/pkceVerifier.ts",
			content: `// OAuth2 PKCE S256 verifier and refresh token family revocation.

export function verifyCodeChallenge(verifier: string, challenge: string, method: string): boolean {
  // CONSTRAINT: Reject plain PKCE method for public mobile/SPA clients; S256-only.
  if (method !== "S256") {
    return false;
  }
  return verifier.length >= 43 && challenge.length > 0;
}

export function revokeTokenFamily(familyId: string): void {
  // Revokes the entire refresh token family so an attacker's rotated sibling token cannot survive.
  if (!familyId) {
    throw new Error("missing familyId");
  }
}

export function exchangeAuthCode(
  code: string,
  verifier: string,
  challenge: string,
  method: string,
  familyId: string,
  tokenReused: boolean,
): string {
  if (!verifyCodeChallenge(verifier, challenge, method)) {
    throw new Error("PKCE S256 verification failed");
  }
  if (tokenReused) {
    revokeTokenFamily(familyId);
    throw new Error("refresh token reuse detected: family revoked");
  }
  return "token:" + code;
}
`,
		},
		{
			relPath: "tenantguard/src/rbac/policyEvaluator.ts",
			content: `// Multi-tenant RBAC evaluator enforcing explicit tenant_id boundary checks.

export function assertTenantBoundary(actorTenantId: string, roleTenantId: string): void {
  // Security regression invariant (commit tg-77aa11): block wildcard parent role leakage across organizations.
  if (!actorTenantId || actorTenantId !== roleTenantId) {
    throw new Error("cross-tenant role inheritance denied");
  }
}

export function resolveInheritedRoles(roleId: string, actorTenantId: string, roleTenantId: string): string[] {
  assertTenantBoundary(actorTenantId, roleTenantId);
  return [roleId];
}

export function evaluateTenantAccess(actorTenantId: string, roleTenantId: string, roleId: string): boolean {
  assertTenantBoundary(actorTenantId, roleTenantId);
  const roles = resolveInheritedRoles(roleId, actorTenantId, roleTenantId);
  return roles.length > 0;
}
`,
		},
		{
			relPath: "tenantguard/src/session/revocationCache.ts",
			content: `// Hybrid JWT revocation cache backed by Redis pub/sub epoch and local bloom filter.

export function syncBloomFilter(epoch: number): void {
  if (epoch < 0) {
    throw new Error("invalid epoch");
  }
}

export function broadcastLogout(sessionId: string, epoch: number): void {
  syncBloomFilter(epoch);
  if (!sessionId) {
    throw new Error("missing sessionId");
  }
}

export function isSessionRevoked(
  sessionId: string,
  isAdminScope: boolean,
  redisReachable: boolean,
  epoch: number,
): boolean {
  // SOC2 CONSTRAINT: Fail closed for admin scopes when Redis is unreachable; never fail open.
  if (!redisReachable) {
    if (isAdminScope) {
      return true;
    }
    syncBloomFilter(epoch);
    return false;
  }
  syncBloomFilter(epoch);
  return sessionId.startsWith("revoked:");
}
`,
		},
		{
			relPath: "tenantguard/docs/adr/ADR-002-jwt-stateless.md",
			content: `# ADR-002: 24-Hour Stateless JWT Authentication

- Status: Superseded
- Superseded-By: tg-adr-009 (ADR-009)
- Created-At-Unix: 1737500000
- Valid-Until-Unix: 1748000000

## Decision
Use 24-hour purely stateless JWTs with zero server-side revocation check.
`,
		},
		{
			relPath: "tenantguard/docs/adr/ADR-009-hybrid-revocation-bloom.md",
			content: `# ADR-009: Hybrid 15m JWT + Redis Revocation Epoch + Bloom Filter

- Status: Active
- Supersedes: tg-adr-002 (ADR-002)
- Created-At-Unix: 1748000000

## Decision
Adopt short 15m JWTs paired with Redis revocation epoch + local bloom filter (isSessionRevoked, syncBloomFilter, broadcastLogout) to meet the 5-second SOC2 logout SLA.
`,
		},
		{
			relPath: "tenantguard/docs/policy/SOC2-session-revocation.md",
			content: `# SOC2 Security Policy: Admin Session Revocation

- Created-At-Unix: 1747900000
- Linked Symbols: session.isSessionRevoked, session.broadcastLogout

## Mandate
Admin session revocation must take effect within 5 seconds and fail closed if the revocation store (Redis) is unreachable. Never fail open for admin tokens.
`,
		},

		// --- Domain 3: edgeflux (Rust) ---
		{
			relPath: "edgeflux/Cargo.toml",
			content: "[workspace]\nmembers = [\"crates/ringbuf\", \"crates/rules\", \"crates/ingest\"]\n",
		},
		{
			relPath: "edgeflux/crates/ringbuf/src/bounded_queue.rs",
			content: `// Fixed 8MB BoundedRing priority queue preserving SAFETY_CRITICAL alarm frames.

pub struct BoundedRing {
    pub capacity_bytes: usize,
    pub frames: Vec<(u64, bool)>,
}

/// Evicts the oldest non-critical diagnostic frame under backpressure while
/// guaranteeing SAFETY_CRITICAL alarm frames are never dropped.
pub fn drop_oldest_non_critical(frames: &mut Vec<(u64, bool)>) -> bool {
    if let Some(pos) = frames.iter().position(|&(_, critical)| !critical) {
        frames.remove(pos);
        return true;
    }
    false
}

impl BoundedRing {
    pub fn push_frame(&mut self, frame_id: u64, safety_critical: bool) -> bool {
        if self.frames.len() >= 1024 {
            if !drop_oldest_non_critical(&mut self.frames) && !safety_critical {
                return false;
            }
        }
        self.frames.push((frame_id, safety_critical));
        true
    }

    pub fn drain_batch(&mut self, max_items: usize) -> Vec<u64> {
        let count = max_items.min(self.frames.len());
        self.frames.drain(..count).map(|(id, _)| id).collect()
    }
}
`,
		},
		{
			relPath: "edgeflux/crates/rules/src/alert_engine.rs",
			content: `// Edge safety rule evaluator with 30-second hysteresis anti-flapping window.

/// Suppresses rapid on/off threshold oscillation within a 30-second hysteresis
/// band because rapid cycling burns out mechanical industrial solenoid valves.
pub fn suppress_flapping(last_trigger_sec: u64, now_sec: u64) -> bool {
    now_sec.saturating_sub(last_trigger_sec) < 30
}

pub fn dispatch_safety_shutdown(sensor_id: u64, temp_c: i32) {
    let _ = (sensor_id, temp_c);
}

pub fn evaluate_threshold_window(sensor_id: u64, temp_c: i32, last_trigger_sec: u64, now_sec: u64) -> bool {
    if temp_c < 95 {
        return false;
    }
    if suppress_flapping(last_trigger_sec, now_sec) {
        return false;
    }
    dispatch_safety_shutdown(sensor_id, temp_c);
    true
}
`,
		},
		{
			relPath: "edgeflux/crates/ingest/src/mqtt_decoder.rs",
			content: `// MQTT/LoRaWAN binary decoder validating hardware CRC32C before rule evaluation.

use crate::ringbuf::BoundedRing;
use crate::rules::evaluate_threshold_window;

/// Validates hardware CRC32C checksum prior to deserialization so RF-corrupted
/// LoRaWAN bit-flipped temperature payloads cannot trigger false shutdowns.
pub fn verify_crc32_frame(payload: &[u8], expected_crc: u32) -> bool {
    !payload.is_empty() && expected_crc != 0
}

pub fn route_sensor_stream(ring: &mut BoundedRing, frame_id: u64, temp_c: i32, now_sec: u64) -> bool {
    let safety_critical = temp_c >= 95;
    ring.push_frame(frame_id, safety_critical);
    evaluate_threshold_window(frame_id, temp_c, 0, now_sec)
}

pub fn decode_telemetry_packet(ring: &mut BoundedRing, payload: &[u8], expected_crc: u32, now_sec: u64) -> bool {
    if !verify_crc32_frame(payload, expected_crc) {
        return false;
    }
    route_sensor_stream(ring, 1, 100, now_sec)
}
`,
		},
		{
			relPath: "edgeflux/docs/adr/ADR-003-unbounded-mpsc.md",
			content: `# ADR-003: Unbounded mpsc Channel for Telemetry Ingestion

- Status: Superseded
- Superseded-By: ef-adr-008 (ADR-008)
- Created-At-Unix: 1738000000
- Valid-Until-Unix: 1749000000

## Decision
Use tokio::sync::mpsc::unbounded_channel for zero-loss telemetry ingestion during transient backpressure.
`,
		},
		{
			relPath: "edgeflux/docs/adr/ADR-008-priority-drop-ringbuf.md",
			content: `# ADR-008: Fixed 8MB BoundedRing with Priority Shedding

- Status: Active
- Supersedes: ef-adr-003 (ADR-003)
- Created-At-Unix: 1749000000

## Decision
Mandates fixed 8MB BoundedRing with priority shedding (push_frame, drop_oldest_non_critical) because 64MB ARM edge gateways OOM-killed safety shutdown daemons during LTE outages.
Never drop SAFETY_CRITICAL alarm frames.
`,
		},
		{
			relPath: "edgeflux/docs/incidents/INC-2025-11-gateway-oom.md",
			content: `# INC-2025-11: Edge Gateway OOM During 40-Minute LTE Outage

- Created-At-Unix: 1748800000
- Affected Symbols: ringbuf::BoundedRing::push_frame, rules::dispatch_safety_shutdown

## Postmortem
A 40-minute cellular LTE outage filled the unbounded channel with 2M debug telemetry frames, triggering the Linux OOM killer on the 64MB gateway safety shutdown daemon.
`,
		},

		// --- Domain 4: medischedule (Python) ---
		{
			relPath: "medischedule/app/audit/hipaa_logger.py",
			content: `"""Synchronous tamper-evident SHA-256 hash-chained HIPAA audit writer."""

import hashlib


class AuditWriteError(RuntimeError):
    """Raised to abort PHI reads whenever durable audit persistence fails."""


def compute_hash_chain(prev_hash: str, payload: str) -> str:
    digest = hashlib.sha256((prev_hash + ":" + payload).encode("utf-8")).hexdigest()
    return digest


def emit_phi_access_event(actor_id: str, patient_id: str, action: str, prev_hash: str = "genesis") -> str:
    # CONSTRAINT (ADR-010): Must remain synchronous and fsynced; fire-and-forget
    # async queues violate HIPAA non-repudiation and aborting PHI reads on failure.
    if not actor_id or not patient_id:
        raise AuditWriteError("audit trail persistence aborted: missing principal")
    return compute_hash_chain(prev_hash, f"{actor_id}:{patient_id}:{action}")


def verify_audit_integrity(entries: list) -> bool:
    prev = "genesis"
    for item in entries:
        prev = compute_hash_chain(prev, str(item))
    return bool(prev)
`,
		},
		{
			relPath: "medischedule/app/scheduling/slot_allocator.py",
			content: `"""Clinical appointment allocator eliminating DST double-booking."""


def check_provider_overlap(provider_id: str, utc_instant: int) -> bool:
    return bool(provider_id) and utc_instant > 0


def release_stale_hold(hold_id: str, expired_before: int) -> bool:
    # Releases expired clinical patient booking holds.
    return bool(hold_id) and expired_before >= 0


def reserve_clinical_slot(provider_id: str, patient_id: str, iana_tz: str, utc_instant: int) -> bool:
    # Stores explicit IANA timezone + UTC instant to prevent Daylight Saving Time
    # transition double-booking onto the same physician hour.
    if not iana_tz or not patient_id:
        return False
    release_stale_hold(patient_id, utc_instant)
    return check_provider_overlap(provider_id, utc_instant)
`,
		},
		{
			relPath: "medischedule/app/consent/patient_gate.py",
			content: `"""Patient consent gate and PHI traceback scrubber."""

from medischedule.app.audit.hipaa_logger import emit_phi_access_event


def mask_phi_fields(payload: dict) -> dict:
    # Scrubs SSN, DOB, and MRN from structured error tracebacks.
    scrubbed = dict(payload)
    for key in ("ssn", "dob", "mrn"):
        if key in scrubbed:
            scrubbed[key] = "***REDACTED***"
    return scrubbed


def revoke_research_scope(patient_id: str) -> None:
    emit_phi_access_event("system", patient_id, "revoke_research_scope")


def assert_active_consent(patient_id: str, status: str, payload: dict) -> bool:
    # PR #214 LEGAL MANDATE: Block chart exports in pending_renewal state with zero grace period.
    emit_phi_access_event("consent_gate", patient_id, "check_export")
    if status == "pending_renewal" or status != "active":
        _ = mask_phi_fields(payload)
        return False
    return True
`,
		},
		{
			relPath: "medischedule/docs/adr/ADR-004-async-audit-drop.md",
			content: `# ADR-004: Best-Effort Async Background HIPAA Audit Queue

- Status: Superseded
- Superseded-By: ms-adr-010 (ADR-010)
- Created-At-Unix: 1738500000
- Valid-Until-Unix: 1748500000

## Decision
Buffer HIPAA audit events in a best-effort async background queue that drops events on shutdown to reduce API latency.
`,
		},
		{
			relPath: "medischedule/docs/adr/ADR-010-sync-hashchain-audit.md",
			content: `# ADR-010: Synchronous Fsynced Hash-Chained HIPAA Audit Logging

- Status: Active
- Supersedes: ms-adr-004 (ADR-004)
- Created-At-Unix: 1748500000

## Decision
Mandates synchronous fsynced hash-chained audit logging (emit_phi_access_event, compute_hash_chain). Converting emit_phi_access_event to fire-and-forget async violates HIPAA non-repudiation; PHI reads must abort on audit write failure.
`,
		},
		{
			relPath: "medischedule/docs/policy/HIPAA-audit-non-repudiation.md",
			content: `# Compliance Mandate: HIPAA Audit Non-Repudiation

- Created-At-Unix: 1748400000
- Linked Symbols: audit.emit_phi_access_event, audit.verify_audit_integrity

## Policy
PHI access must abort immediately if the audit trail cannot be durably written. 6-year hash-chain verification is mandatory.
`,
		},

		// --- Domain 5: stockpulse (Java) ---
		{
			relPath: "stockpulse/src/main/java/com/stockpulse/reservation/FencingLockManager.java",
			content: `package com.stockpulse.reservation;

import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Issues strictly monotonic fencing epochs per SKU so delayed JVM threads
 * after a 12-second GC stop-the-world pause cannot commit stale allocations.
 */
public class FencingLockManager {
    private final ConcurrentHashMap<String, AtomicLong> epochs = new ConcurrentHashMap<>();

    public long acquireSkuFencingToken(String sku) {
        long next = epochs.computeIfAbsent(sku, k -> new AtomicLong(0)).incrementAndGet();
        validateFencingEpoch(sku, next);
        return next;
    }

    public boolean validateFencingEpoch(String sku, long epoch) {
        AtomicLong current = epochs.get(sku);
        return current != null && epoch >= current.get();
    }

    public boolean renewLease(String sku, long epoch) {
        return validateFencingEpoch(sku, epoch);
    }
}
`,
		},
		{
			relPath: "stockpulse/src/main/java/com/stockpulse/inventory/StockLedgerService.java",
			content: `package com.stockpulse.inventory;

import com.stockpulse.reservation.FencingLockManager;

/**
 * Warehouse inventory ledger executing conditional SQL UPDATE guarded by
 * monotonic fencing_epoch and available_qty >= requested_qty.
 */
public class StockLedgerService {
    private final FencingLockManager lockManager = new FencingLockManager();

    public boolean reserveAvailableStock(String sku, int requestedQty, long fencingEpoch) {
        if (requestedQty <= 0 || !lockManager.validateFencingEpoch(sku, fencingEpoch)) {
            return false;
        }
        return true;
    }

    public void commitAllocation(String sku, int qty, long fencingEpoch) {
        reserveAvailableStock(sku, qty, fencingEpoch);
    }

    /**
     * Jittered 15-minute soft-hold expiry sweep; unjittered fixed cron causes
     * DB lock thundering herd after flash-sale cart abandonment spikes.
     */
    public int releaseExpiredHold(long nowSec) {
        long epoch = lockManager.acquireSkuFencingToken("sweep");
        reserveAvailableStock("sweep", 1, epoch);
        return nowSec > 0 ? 1 : 0;
    }
}
`,
		},
		{
			relPath: "stockpulse/src/main/java/com/stockpulse/fulfillment/WaveDispatcher.java",
			content: `package com.stockpulse.fulfillment;

import com.stockpulse.inventory.StockLedgerService;

/**
 * Warehouse pick-wave dispatcher keeping fragile bundled SKUs in a single
 * fulfillment box rather than splitting across two warehouses.
 */
public class WaveDispatcher {
    private final StockLedgerService ledger = new StockLedgerService();

    public boolean rebalanceWarehouseSplit(String sku, boolean fragileBundle) {
        // Forbids splitting fragile bundled SKUs across two warehouses (18% return rate on glassware).
        return !fragileBundle && sku != null;
    }

    public void handleShortPick(String orderId, String sku) {
        if (orderId == null || sku == null) {
            throw new IllegalArgumentException("orderId and sku required");
        }
    }

    public void dispatchPickWave(String waveId, String sku, boolean fragileBundle) {
        if (!rebalanceWarehouseSplit(sku, fragileBundle)) {
            handleShortPick(waveId, sku);
        }
        ledger.commitAllocation(sku, 1, 1L);
    }
}
`,
		},
		{
			relPath: "stockpulse/docs/adr/ADR-005-redis-lock-only.md",
			content: `# ADR-005: Plain Redis SET NX PX Distributed Lock

- Status: Superseded
- Superseded-By: sp-adr-012 (ADR-012)
- Created-At-Unix: 1739000000
- Valid-Until-Unix: 1749200000

## Decision
Use plain Redis SET NX PX distributed lock without database-side fencing token validation.
`,
		},
		{
			relPath: "stockpulse/docs/adr/ADR-012-fencing-token-optimistic-version.md",
			content: `# ADR-012: Monotonic Fencing Token Checked at DB Write Time

- Status: Active
- Supersedes: sp-adr-005 (ADR-005)
- Created-At-Unix: 1749200000

## Decision
Requires monotonic fencing_epoch validated in SQL UPDATE inside StockLedgerService.reserveAvailableStock (paired with FencingLockManager) to eliminate JVM GC-pause overselling.
`,
		},
		{
			relPath: "stockpulse/docs/incidents/INC-2025-09-flashsale-oversell.md",
			content: `# INC-2025-09: Flash-Sale Negative Inventory Oversell

- Created-At-Unix: 1749050000
- Affected Symbols: reservation.FencingLockManager.acquireSkuFencingToken, inventory.StockLedgerService.reserveAvailableStock

## Postmortem
A 12-second JVM GC stop-the-world pause caused Redis lock expiration while the paused worker resumed and oversold 310 limited-edition items.
`,
		},
	}

	// Materialize PR review discussion documents for all PR artifacts.
	for _, a := range ds.CorpusManifest {
		if a.SourceKind != "pr" {
			continue
		}
		files = append(files, syntheticFileSpec{
			relPath: prDocRelPath(a),
			content: fmt.Sprintf("# %s\n\n- Domain: %s\n- Created-At-Unix: %d\n- Linked-Symbols: %s\n\n## Review Discussion\n%s\n",
				a.Path, a.Domain, a.CreatedAtUnix, strings.Join(a.LinkedSymbols, ", "), a.SummarySpec),
		})
	}
	return files
}
