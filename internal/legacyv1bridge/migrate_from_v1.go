package legacyv1bridge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/graph/persist"
	"github.com/0xmhha/knowledge-system/internal/retrieval/trigram"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
	"github.com/0xmhha/knowledge-system/pkg/system/testpath"
)

// ImportStats summarizes the result of migrating a legacy Schema 1.x graph.db
// to normalized SQLite v2.0.
type ImportStats struct {
	ViewGen          int64
	V1Bytes          int64
	V2Bytes          int64
	V1Nodes          int
	V2Symbols        int
	V2StmtFacts      int
	V1Edges          int
	V2Edges          int
	V1Blobs          int
	V2FileBlobs      int
	V1NodePRs        int
	V2ChangeRequests int
	V2SymbolChanges  int
	TrigramRows      int
}

type v1Node struct {
	ID            string
	Type          string
	Name          string
	QualifiedName string
	CanonicalID   string
	FilePath      string
	StartLine     int
	EndLine       int
	StartByte     int
	EndByte       int
	Language      string
	Visibility    string
	Signature     string
	DocComment    string
	InDegree      int
	OutDegree     int
	PageRank      float64
	Confidence    string
	SubKind       string
	Attrs         string
	SearchTokens  string
	SimpleName    string
	IsTest        bool
}

type v1Edge struct {
	Src          string
	Dst          string
	Type         string
	Line         int
	Count        int
	Confidence   string
	DispatchKind string
}

// ImportFromLegacyDB reads a Schema 1.x graph.db at v1Path and materializes
// a normalized SQLite v2.0 database at v2Path.
func ImportFromLegacyDB(v1Path, v2Path string) (ImportStats, error) {
	var stats ImportStats

	v1Info, err := os.Stat(v1Path)
	if err != nil {
		return stats, fmt.Errorf("stat v1 db %s: %w", v1Path, err)
	}
	stats.V1Bytes = v1Info.Size()

	v1DB, err := openLegacyReadOnly(v1Path)
	if err != nil {
		return stats, err
	}
	defer func() { _ = v1DB.Close() }()

	if err := os.Remove(v2Path); err != nil && !os.IsNotExist(err) {
		return stats, fmt.Errorf("remove existing v2 db %s: %w", v2Path, err)
	}

	v2Store, err := sqlite.Open(v2Path)
	if err != nil {
		return stats, err
	}
	defer func() { _ = v2Store.Close() }()

	if err := v2Store.Migrate(); err != nil {
		return stats, err
	}
	if err := v2Store.DropBulkIndexes(); err != nil {
		return stats, err
	}

	manifestKV, err := readV1Manifest(v1DB)
	if err != nil {
		return stats, err
	}
	viewGen, err := v2Store.BeginViewGen(0, manifestKV["src_commit"], false)
	if err != nil {
		return stats, err
	}
	stats.ViewGen = viewGen

	v1Nodes, err := readV1Nodes(v1DB)
	if err != nil {
		return stats, err
	}
	stats.V1Nodes = len(v1Nodes)

	v1Blobs, err := readV1Blobs(v1DB)
	if err != nil {
		return stats, err
	}
	stats.V1Blobs = len(v1Blobs)

	// Read v1 edges upfront so we know which LocalVariable nodes participate in
	// concurrency/lock/channel edges and can drop plain local variables (`err`, `i`).
	v1Edges, err := readV1Edges(v1DB)
	if err != nil {
		return stats, err
	}
	stats.V1Edges = len(v1Edges)

	keepLocalVar := make(map[string]bool)
	for _, e := range v1Edges {
		switch e.Type {
		case string(types.EdgeAcquiresLock), string(types.EdgeReleasesLock), string(types.EdgeAccessedUnderLock),
			string(types.EdgeSendsTo), string(types.EdgeRecvsFrom), string(types.EdgeCloses),
			string(types.EdgeTriggers), string(types.EdgeFlowsTo), string(types.EdgeOperatesOn):
			keepLocalVar[e.Src] = true
			keepLocalVar[e.Dst] = true
		}
	}

	// Classify v1 nodes into declarations, statements, and git meta-nodes.
	declNodes := make([]v1Node, 0, len(v1Nodes)/4+1)
	stmtNodes := make(map[string]v1Node)
	commitNodes := make(map[string]v1Node)
	hunkNodes := make(map[string]v1Node)
	fileTestFlag := make(map[string]bool)
	fileLang := make(map[string]string)

	for _, n := range v1Nodes {
		if n.FilePath != "" && n.FilePath != types.ExternalFilePath {
			if n.IsTest || testpath.IsTest(n.FilePath) {
				fileTestFlag[n.FilePath] = true
			} else if _, ok := fileTestFlag[n.FilePath]; !ok {
				fileTestFlag[n.FilePath] = false
			}
			if _, ok := fileLang[n.FilePath]; !ok && n.Language != "" {
				fileLang[n.FilePath] = normalizeLang(n.Language)
			}
		}
		nt := types.NodeType(n.Type)
		switch {
		case nt.IsStatement():
			stmtNodes[n.ID] = n
		case nt == types.NodeCommit:
			commitNodes[n.ID] = n
		case nt == types.NodeHunk:
			hunkNodes[n.ID] = n
		case nt == types.NodeImport || nt == types.NodeExport:
			// Imports/exports are file-level plumbing, not declaration symbols.
		case nt == types.NodeLocalVariable && !keepLocalVar[n.ID]:
			// Drop noisy intra-function locals unless referenced by concurrency edges.
		default:
			declNodes = append(declNodes, n)
		}
	}

	// Reconstruct 1 deduplicated FileBlob per source file.
	fileContentByPath, err := reconstructFileContents(v1Nodes, v1Blobs)
	if err != nil {
		return stats, err
	}
	fileIDByPath := make(map[string]int64, len(fileContentByPath))
	fileLayerByPath := make(map[string]model.Layer, len(fileContentByPath))
	fileBlobs := make([]model.FileBlob, 0, len(fileContentByPath))

	sortedPaths := make([]string, 0, len(fileContentByPath))
	for fp := range fileContentByPath {
		sortedPaths = append(sortedPaths, fp)
	}
	sort.Strings(sortedPaths)

	for _, fp := range sortedPaths {
		raw := fileContentByPath[fp]
		layer := classifyFileLayer(fp, fileTestFlag[fp])
		fileID := identity.FileID(viewGen, fp)
		lang := fileLang[fp]
		if lang == "" {
			lang = inferLangFromPath(fp)
		}
		sum := sha256.Sum256(raw)
		fileIDByPath[fp] = fileID
		fileLayerByPath[fp] = layer
		fileBlobs = append(fileBlobs, model.FileBlob{
			FileID:    fileID,
			ViewGen:   viewGen,
			FilePath:  fp,
			Language:  lang,
			Layer:     layer,
			SHA256:    hex.EncodeToString(sum[:]),
			ByteLen:   len(raw),
			LineCount: len(sqlite.ComputeLineOffsets(raw)),
			Content:   raw,
		})
	}
	if err := v2Store.InsertFileBlobs(fileBlobs); err != nil {
		return stats, err
	}
	stats.V2FileBlobs = len(fileBlobs)

	// Convert declaration nodes into Universal Symbol Contract v2 symbols.
	v2Syms := make([]model.Symbol, 0, len(declNodes))
	v1IDToPK := make(map[string]int64, len(declNodes))
	v1IDToSymID := make(map[string]string, len(declNodes))
	symLayerByPK := make(map[int64]model.Layer, len(declNodes))
	seenSymIDs := make(map[string]int, len(declNodes))
	seenPKs := make(map[int64]struct{}, len(declNodes))

	for _, n := range declNodes {
		symID := buildCanonicalSymbolID(n, seenSymIDs)
		symPK := identity.SymPK(symID)
		for {
			if _, dup := seenPKs[symPK]; !dup {
				break
			}
			symID = fmt.Sprintf("%s@pk%d", symID, len(seenPKs))
			symPK = identity.SymPK(symID)
		}
		seenPKs[symPK] = struct{}{}

		layer := model.LayerProduction
		if n.Type == string(types.NodeExternal) || n.FilePath == types.ExternalFilePath {
			layer = model.LayerOutside
		} else if fl, ok := fileLayerByPath[n.FilePath]; ok {
			layer = fl
		} else if n.IsTest || testpath.IsTest(n.FilePath) {
			layer = model.LayerTest
		}

		fileID := int64(0)
		if layer != model.LayerOutside && n.FilePath != "" {
			fileID = fileIDByPath[n.FilePath]
		}

		simple := n.SimpleName
		if simple == "" {
			simple = identity.SimpleName(n.QualifiedName)
			if simple == "" {
				simple = n.Name
			}
		}
		tokens := n.SearchTokens
		if tokens == "" {
			tokens = dedupSearchTokens(bm25.Tokenize(n.Name + " " + n.QualifiedName))
		} else {
			tokens = dedupSearchTokens(strings.Fields(tokens))
		}

		sym := model.Symbol{
			SymPK:         symPK,
			ViewGen:       viewGen,
			SymbolID:      symID,
			Language:      normalizeLang(n.Language),
			Kind:          legacyNodeTypeToV2Kind(types.NodeType(n.Type)),
			LangKind:      n.Type,
			SubKind:       n.SubKind,
			Name:          n.Name,
			SimpleName:    simple,
			QualifiedName: n.QualifiedName,
			FileID:        fileID,
			StartLine:     n.StartLine,
			EndLine:       n.EndLine,
			StartByte:     n.StartByte,
			EndByte:       n.EndByte,
			Layer:         layer,
			ConfigMask:    1,
			Visibility:    n.Visibility,
			Signature:     n.Signature,
			DocSummary:    firstSummaryLine(n.DocComment),
			SearchTokens:  tokens,
			Provenance:    confidenceToTier(n.Confidence),
			InDegree:      n.InDegree,
			OutDegree:     n.OutDegree,
			Authority:     n.PageRank,
			IsReachable:   true,
			AttrsJSON:     n.Attrs,
		}
		v2Syms = append(v2Syms, sym)
		v1IDToPK[n.ID] = symPK
		v1IDToSymID[n.ID] = symID
		symLayerByPK[symPK] = layer
	}

	if err := v2Store.InsertSymbols(v2Syms); err != nil {
		return stats, err
	}
	stats.V2Symbols = len(v2Syms)

	// Route v1 edges into:
	//  - v2 declaration-to-declaration edges
	//  - statement ownership / enclosing / target links for stmt_facts
	//  - git commit/hunk links for 3NF symbol_changes
	stmtOwner := make(map[string]int64, len(stmtNodes))
	stmtParent := make(map[string]string)
	stmtTarget := make(map[string]int64)
	hunkToCommit := make(map[string]string)
	commitSymPairs := make(map[string]map[string]struct{})
	addCommitSym := func(commitID, symID string) {
		if commitID == "" || symID == "" {
			return
		}
		set := commitSymPairs[commitID]
		if set == nil {
			set = make(map[string]struct{})
			commitSymPairs[commitID] = set
		}
		set[symID] = struct{}{}
	}

	var v2Edges []model.Edge
	for _, e := range v1Edges {
		switch e.Type {
		case string(types.EdgeContains):
			if _, isStmt := stmtNodes[e.Dst]; isStmt {
				if ownerPK, ok := v1IDToPK[e.Src]; ok {
					stmtOwner[e.Dst] = ownerPK
					continue
				}
			}
		case string(types.EdgeEncloses):
			if _, isSrcStmt := stmtNodes[e.Src]; isSrcStmt {
				if _, isDstStmt := stmtNodes[e.Dst]; isDstStmt {
					stmtParent[e.Dst] = e.Src
					continue
				}
			}
		case string(types.EdgeSiteCalls), string(types.EdgeJumpsTo), string(types.EdgeOperatesOn):
			if _, isStmt := stmtNodes[e.Src]; isStmt {
				if targetPK, ok := v1IDToPK[e.Dst]; ok {
					stmtTarget[e.Src] = targetPK
					continue
				}
			}
		case string(types.EdgeHasHunk):
			if _, isCommit := commitNodes[e.Src]; isCommit {
				if _, isHunk := hunkNodes[e.Dst]; isHunk {
					hunkToCommit[e.Dst] = e.Src
					continue
				}
			}
		case string(types.EdgeChangedIn):
			if symID, ok := v1IDToSymID[e.Src]; ok {
				if _, isCommit := commitNodes[e.Dst]; isCommit {
					addCommitSym(e.Dst, symID)
					continue
				}
			}
		case string(types.EdgeModifies):
			if _, isHunk := hunkNodes[e.Src]; isHunk {
				if symID, ok := v1IDToSymID[e.Dst]; ok {
					if commitID, hasCommit := hunkToCommit[e.Src]; hasCommit {
						addCommitSym(commitID, symID)
					}
					continue
				}
			}
		case string(types.EdgeBlame), string(types.EdgeAdjacent):
			continue
		}

		srcPK, hasSrc := v1IDToPK[e.Src]
		dstPK, hasDst := v1IDToPK[e.Dst]
		if !hasSrc || !hasDst {
			continue
		}
		kindID, ok := model.ParseEdgeKindID(e.Type)
		if !ok {
			continue
		}
		crossLayer := !isProdScope(symLayerByPK[srcPK]) || !isProdScope(symLayerByPK[dstPK])
		v2Edges = append(v2Edges, model.Edge{
			ViewGen:      viewGen,
			SrcPK:        srcPK,
			DstPK:        dstPK,
			KindID:       kindID,
			Line:         e.Line,
			Count:        e.Count,
			Provenance:   confidenceToTier(e.Confidence),
			DispatchKind: e.DispatchKind,
			ConfigMask:   1,
			IsCrossLayer: crossLayer,
		})
	}

	if err := v2Store.InsertEdges(v2Edges); err != nil {
		return stats, err
	}
	stats.V2Edges = len(v2Edges)

	// Propagate ownerPK through nested statement enclosures (e.g. IfStmt -> CallSite).
	resolvedAny := true
	for resolvedAny {
		resolvedAny = false
		for childID, parentID := range stmtParent {
			if _, has := stmtOwner[childID]; has {
				continue
			}
			if ownerPK, ok := stmtOwner[parentID]; ok {
				stmtOwner[childID] = ownerPK
				resolvedAny = true
			}
		}
	}

	// Build compact stmt_facts grouped by owner_pk.
	stmtsByOwner := make(map[int64][]v1Node)
	for stmtID, sn := range stmtNodes {
		ownerPK, ok := stmtOwner[stmtID]
		if !ok {
			continue
		}
		stmtsByOwner[ownerPK] = append(stmtsByOwner[ownerPK], sn)
	}

	var v2Facts []model.StmtFact
	for ownerPK, list := range stmtsByOwner {
		sort.Slice(list, func(i, j int) bool {
			if list[i].StartLine != list[j].StartLine {
				return list[i].StartLine < list[j].StartLine
			}
			if list[i].StartByte != list[j].StartByte {
				return list[i].StartByte < list[j].StartByte
			}
			return list[i].ID < list[j].ID
		})
		ordByID := make(map[string]int, len(list))
		for idx, sn := range list {
			ordByID[sn.ID] = idx
		}
		for idx, sn := range list {
			parentOrd := -1
			if pID, ok := stmtParent[sn.ID]; ok {
				if po, exists := ordByID[pID]; exists {
					parentOrd = po
				}
			}
			v2Facts = append(v2Facts, model.StmtFact{
				OwnerPK:   ownerPK,
				StmtOrd:   idx,
				ParentOrd: parentOrd,
				FactKind:  stmtNodeTypeToFactKind(types.NodeType(sn.Type)),
				StartLine: sn.StartLine,
				EndLine:   sn.EndLine,
				TargetPK:  stmtTarget[sn.ID],
				MetaTag:   sn.SubKind,
			})
		}
	}
	if err := v2Store.InsertStmtFacts(v2Facts); err != nil {
		return stats, err
	}
	stats.V2StmtFacts = len(v2Facts)

	// Normalize history: Commit meta-nodes + node_prs -> change_requests + symbol_changes.
	crMap := make(map[string]model.ChangeRequest)
	var symChanges []model.SymbolChange

	for commitID, cn := range commitNodes {
		sha := strings.TrimPrefix(cn.QualifiedName, "commit:")
		if sha == "" {
			sha = cn.ID
		}
		cr := model.ChangeRequest{
			CRID:         sha,
			Title:        cn.Signature,
			IntentSource: "commit_msg",
		}
		if cn.Attrs != "" {
			var attrs legacyAttrsPayload
			if json.Unmarshal([]byte(cn.Attrs), &attrs) == nil && attrs.Commit != nil {
				cr.Title = attrs.Commit.Subject
				cr.IntentSummary = attrs.Commit.Body
				cr.AuthorRole = attrs.Commit.Author
				cr.CommittedAt = attrs.Commit.CommitTime
				cr.Repo = attrs.Commit.PRRepo
				if attrs.Commit.PR > 0 {
					n := attrs.Commit.PR
					cr.PRNumber = &n
				}
			}
		}
		crMap[cr.CRID] = cr
		for symID := range commitSymPairs[commitID] {
			symChanges = append(symChanges, model.SymbolChange{
				SymbolID:   symID,
				CRID:       cr.CRID,
				ChangeKind: "modified",
			})
		}
	}

	prCount, err := readAndNormalizeV1PRs(v1DB, v1IDToSymID, crMap, &symChanges)
	if err != nil {
		return stats, err
	}
	stats.V1NodePRs = prCount

	crs := make([]model.ChangeRequest, 0, len(crMap))
	for _, cr := range crMap {
		crs = append(crs, cr)
	}
	if err := v2Store.InsertChangeRequests(crs); err != nil {
		return stats, err
	}
	if err := v2Store.InsertSymbolChanges(symChanges); err != nil {
		return stats, err
	}
	stats.V2ChangeRequests = len(crs)
	stats.V2SymbolChanges = len(symChanges)

	// Build file_trigrams per layer using trigram.EncodePostings.
	triRows := buildFileTrigramRows(viewGen, fileBlobs)
	if err := v2Store.InsertFileTrigrams(triRows); err != nil {
		return stats, err
	}
	stats.TrigramRows = len(triRows)

	// Copy manifest (dropping legacy per-file JSON cache superseded by file_blobs),
	// rebuild FTS5 + covering indexes, and publish view_gen.
	delete(manifestKV, "files")
	manifestKV["schema_version"] = "2.0"
	manifestKV["engine"] = "graph"
	if err := v2Store.SetManifest(manifestKV); err != nil {
		return stats, err
	}
	if err := v2Store.RebuildSymbolFTS(viewGen); err != nil {
		return stats, err
	}
	if err := v2Store.RebuildBulkIndexes(); err != nil {
		return stats, err
	}
	if err := v2Store.PublishViewGen(viewGen); err != nil {
		return stats, err
	}
	if err := compactWithPageSize(v2Store.DB(), 2048); err != nil {
		return stats, err
	}

	v2Info, err := os.Stat(v2Path)
	if err != nil {
		return stats, fmt.Errorf("stat v2 db %s: %w", v2Path, err)
	}
	stats.V2Bytes = v2Info.Size()
	return stats, nil
}

func compactWithPageSize(db *sql.DB, pageSize int) error {
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode = DELETE`); err != nil {
		return fmt.Errorf("set journal_mode delete: %w", err)
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA page_size = %d`, pageSize)); err != nil {
		return fmt.Errorf("set page_size %d: %w", pageSize, err)
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode = WAL`); err != nil {
		return fmt.Errorf("restore journal_mode wal: %w", err)
	}
	return nil
}

func dedupSearchTokens(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return strings.Join(out, " ")
}

func openLegacyReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("abs v1 path %s: %w", path, err)
	}
	uri := url.URL{
		Scheme:   "file",
		Path:     abs,
		RawQuery: "mode=ro&_pragma=busy_timeout(5000)",
	}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, fmt.Errorf("open v1 db %s: %w", path, err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping v1 db %s: %w", path, err)
	}
	return db, nil
}

func v1TableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func v1TableExists(db *sql.DB, table string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
	return n > 0, err
}

func readV1Manifest(db *sql.DB) (map[string]string, error) {
	ok, err := v1TableExists(db, "manifest")
	if err != nil || !ok {
		return map[string]string{}, err
	}
	rows, err := db.Query(`SELECT key, value FROM manifest`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func readV1Nodes(db *sql.DB) ([]v1Node, error) {
	cols, err := v1TableColumns(db, "nodes")
	if err != nil {
		return nil, fmt.Errorf("inspect v1 nodes columns: %w", err)
	}
	colOrEmpty := func(name string) string {
		if cols[name] {
			return `COALESCE(` + name + `, '')`
		}
		return `''`
	}
	isTestExpr := `0`
	if cols["is_test"] {
		isTestExpr = `COALESCE(is_test, 0)`
	}

	q := `SELECT id, type, name, qualified_name, ` + colOrEmpty("canonical_id") + `,
		file_path, start_line, end_line, start_byte, end_byte, language,
		COALESCE(visibility,''), COALESCE(signature,''), COALESCE(doc_comment,''),
		in_degree, out_degree, pagerank, confidence, COALESCE(sub_kind,''),
		` + colOrEmpty("attrs") + `, ` + colOrEmpty("search_tokens") + `, ` + colOrEmpty("simple_name") + `, ` + isTestExpr + `
		FROM nodes`
	rows, err := db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("query v1 nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []v1Node
	for rows.Next() {
		var n v1Node
		var isTest int
		if err := rows.Scan(
			&n.ID, &n.Type, &n.Name, &n.QualifiedName, &n.CanonicalID,
			&n.FilePath, &n.StartLine, &n.EndLine, &n.StartByte, &n.EndByte, &n.Language,
			&n.Visibility, &n.Signature, &n.DocComment,
			&n.InDegree, &n.OutDegree, &n.PageRank, &n.Confidence, &n.SubKind,
			&n.Attrs, &n.SearchTokens, &n.SimpleName, &isTest,
		); err != nil {
			return nil, fmt.Errorf("scan v1 node: %w", err)
		}
		n.IsTest = isTest != 0
		out = append(out, n)
	}
	return out, rows.Err()
}

func readV1Blobs(db *sql.DB) (map[string][]byte, error) {
	ok, err := v1TableExists(db, "blobs")
	if err != nil || !ok {
		return map[string][]byte{}, err
	}
	rows, err := db.Query(`SELECT node_id, source FROM blobs`)
	if err != nil {
		return nil, fmt.Errorf("query v1 blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string][]byte)
	for rows.Next() {
		var id string
		var src []byte
		if err := rows.Scan(&id, &src); err != nil {
			return nil, fmt.Errorf("scan v1 blob: %w", err)
		}
		out[id] = src
	}
	return out, rows.Err()
}

func readV1Edges(db *sql.DB) ([]v1Edge, error) {
	cols, err := v1TableColumns(db, "edges")
	if err != nil {
		return nil, fmt.Errorf("inspect v1 edges columns: %w", err)
	}
	dkExpr := `''`
	if cols["dispatch_kind"] {
		dkExpr = `COALESCE(dispatch_kind, '')`
	}
	rows, err := db.Query(
		`SELECT src, dst, type, COALESCE(line, 0), count, confidence, ` + dkExpr + ` FROM edges`,
	)
	if err != nil {
		return nil, fmt.Errorf("query v1 edges: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []v1Edge
	for rows.Next() {
		var e v1Edge
		if err := rows.Scan(&e.Src, &e.Dst, &e.Type, &e.Line, &e.Count, &e.Confidence, &e.DispatchKind); err != nil {
			return nil, fmt.Errorf("scan v1 edge: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func readAndNormalizeV1PRs(db *sql.DB, v1IDToSymID map[string]string, crMap map[string]model.ChangeRequest, symChanges *[]model.SymbolChange) (int, error) {
	ok, err := v1TableExists(db, "node_prs")
	if err != nil || !ok {
		return 0, err
	}
	rows, err := db.Query(`SELECT node_id, number, COALESCE(title,''), COALESCE(summary,''), COALESCE(base_sha,''), COALESCE(head_sha,''), merged_at, COALESCE(repo,'') FROM node_prs`)
	if err != nil {
		return 0, fmt.Errorf("query v1 node_prs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type linkKey struct{ symID, crID string }
	seenLinks := make(map[linkKey]struct{})
	count := 0
	for rows.Next() {
		var nodeID, title, summary, baseSHA, headSHA, mergedAt, repo string
		var number int
		if err := rows.Scan(&nodeID, &number, &title, &summary, &baseSHA, &headSHA, &mergedAt, &repo); err != nil {
			return 0, fmt.Errorf("scan v1 node_pr: %w", err)
		}
		count++
		crID := headSHA
		if number > 0 {
			crID = fmt.Sprintf("pr:%s#%d", repo, number)
		} else if crID == "" {
			crID = baseSHA
		}
		if crID == "" {
			crID = fmt.Sprintf("pr:%s@%s", repo, mergedAt)
		}
		var ts int64
		if t, perr := time.Parse(time.RFC3339, mergedAt); perr == nil {
			ts = t.UTC().Unix()
		}
		if _, exists := crMap[crID]; !exists {
			var prPtr *int
			if number > 0 {
				n := number
				prPtr = &n
			}
			crMap[crID] = model.ChangeRequest{
				CRID:          crID,
				Repo:          repo,
				PRNumber:      prPtr,
				Title:         title,
				IntentSummary: summary,
				IntentSource:  "pr",
				CommittedAt:   ts,
			}
		}
		if symID, ok := v1IDToSymID[nodeID]; ok {
			lk := linkKey{symID, crID}
			if _, dup := seenLinks[lk]; !dup {
				seenLinks[lk] = struct{}{}
				*symChanges = append(*symChanges, model.SymbolChange{
					SymbolID:   symID,
					CRID:       crID,
					ChangeKind: "modified",
				})
			}
		}
	}
	return count, rows.Err()
}

func reconstructFileContents(nodes []v1Node, blobs map[string][]byte) (map[string][]byte, error) {
	out := make(map[string][]byte)
	byFile := make(map[string][]v1Node)

	for _, n := range nodes {
		if n.FilePath == "" || n.FilePath == types.ExternalFilePath {
			continue
		}
		if n.Type == string(types.NodeHunk) || n.Type == string(types.NodeCommit) {
			continue
		}
		if n.Type == string(types.NodeFile) {
			if raw, ok := blobs[n.ID]; ok {
				txt, err := persist.BlobText(raw)
				if err != nil {
					return nil, err
				}
				out[n.FilePath] = txt
				continue
			}
		}
		byFile[n.FilePath] = append(byFile[n.FilePath], n)
	}

	// Fallback for files lacking a File-node blob: reconstruct from node byte spans.
	for fp, fNodes := range byFile {
		if _, ok := out[fp]; ok {
			continue
		}
		maxEnd := 0
		hasSpan := false
		for _, n := range fNodes {
			if raw, ok := blobs[n.ID]; ok && n.EndByte > maxEnd {
				if n.StartByte == 0 && len(raw) > maxEnd {
					maxEnd = len(raw)
				} else if n.EndByte > maxEnd {
					maxEnd = n.EndByte
				}
				hasSpan = true
			}
		}
		if !hasSpan || maxEnd == 0 {
			continue
		}
		buf := make([]byte, maxEnd)
		for _, n := range fNodes {
			raw, ok := blobs[n.ID]
			if !ok {
				continue
			}
			txt, err := persist.BlobText(raw)
			if err != nil {
				continue
			}
			if n.StartByte >= 0 && n.StartByte+len(txt) <= len(buf) {
				copy(buf[n.StartByte:], txt)
			}
		}
		out[fp] = buf
	}
	return out, nil
}

func buildCanonicalSymbolID(n v1Node, seen map[string]int) string {
	lang := normalizeLang(n.Language)
	if lang == "" || !identity.IsSupportedLang(lang) {
		lang = inferLangFromPath(n.FilePath)
		if lang == "" {
			lang = identity.LangGo
		}
	}

	moduleID := extractModuleID(n)
	symPath := extractSymbolPath(n, moduleID)
	localDisamb := ""

	if n.Name == "init" || n.Type == string(types.NodeLocalVariable) {
		fileRel := n.FilePath
		if fileRel == "" {
			fileRel = n.ID
		}
		localDisamb = fmt.Sprintf("%s:%d", fileRel, n.StartLine)
	}

	candidate := identity.Format(identity.Parts{
		Lang:        lang,
		ModuleID:    moduleID,
		SymbolPath:  symPath,
		LocalDisamb: localDisamb,
	})
	if count, dup := seen[candidate]; dup {
		seen[candidate] = count + 1
		fileRel := n.FilePath
		if fileRel == "" {
			fileRel = "node"
		}
		disamb := fmt.Sprintf("%s:%d:%d", fileRel, n.StartLine, count+1)
		if localDisamb != "" {
			disamb = fmt.Sprintf("%s:%d", localDisamb, count+1)
		}
		candidate = identity.Format(identity.Parts{
			Lang:        lang,
			ModuleID:    moduleID,
			SymbolPath:  symPath,
			LocalDisamb: disamb,
		})
	} else {
		seen[candidate] = 1
	}
	return candidate
}

func extractModuleID(n v1Node) string {
	if n.Attrs != "" {
		var attrs legacyAttrsPayload
		if json.Unmarshal([]byte(n.Attrs), &attrs) == nil && attrs.External != nil && attrs.External.Path != "" {
			if attrs.External.Version != "" {
				return attrs.External.Path + "@" + attrs.External.Version
			}
			return attrs.External.Path
		}
	}
	if n.CanonicalID != "" {
		// Go canonical_id forms: "pkg/path.Symbol" or "pkg/path.(*Recv).Method".
		if idx := strings.Index(n.CanonicalID, ".("); idx > 0 {
			return n.CanonicalID[:idx]
		}
		if idx := strings.LastIndexByte(n.CanonicalID, '.'); idx > 0 {
			prefix := n.CanonicalID[:idx]
			if strings.Contains(prefix, "/") {
				return prefix
			}
		}
	}
	if n.FilePath != "" && n.FilePath != types.ExternalFilePath {
		dir := filepath.ToSlash(filepath.Dir(n.FilePath))
		if dir != "." && dir != "" {
			return dir
		}
		return filepath.ToSlash(n.FilePath)
	}
	return "root"
}

func extractSymbolPath(n v1Node, moduleID string) string {
	if n.CanonicalID != "" {
		baseMod := moduleID
		if at := strings.IndexByte(baseMod, '@'); at > 0 {
			baseMod = baseMod[:at]
		}
		if strings.HasPrefix(n.CanonicalID, baseMod+".") {
			rest := strings.TrimPrefix(n.CanonicalID, baseMod+".")
			if rest != "" {
				return rest
			}
		}
		return n.CanonicalID
	}
	if n.QualifiedName != "" {
		return n.QualifiedName
	}
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

func buildFileTrigramRows(viewGen int64, blobs []model.FileBlob) []sqlite.FileTrigram {
	byLayer := make(map[int][]model.FileBlob)
	for _, b := range blobs {
		li := b.Layer.Int()
		if li < 0 || li > 2 {
			continue
		}
		byLayer[li] = append(byLayer[li], b)
	}

	var rows []sqlite.FileTrigram
	for layerInt, list := range byLayer {
		sort.Slice(list, func(i, j int) bool { return list[i].FileID < list[j].FileID })
		postings := make(map[trigram.Trigram][]uint32)
		for idx, fb := range list {
			docID := uint32(idx)
			extractFileTrigrams(docID, fb.Content, postings)
		}
		for tri, ids := range postings {
			var triBytes [3]byte
			triBytes[0] = byte(tri >> 16)
			triBytes[1] = byte(tri >> 8)
			triBytes[2] = byte(tri)
			rows = append(rows, sqlite.FileTrigram{
				ViewGen:        viewGen,
				Layer:          layerInt,
				Trigram:        triBytes,
				PostingRoaring: trigram.EncodePostings(ids),
			})
		}
	}
	return rows
}

func extractFileTrigrams(docID uint32, content []byte, postings map[trigram.Trigram][]uint32) {
	if len(content) < 3 {
		return
	}
	add := func(tri trigram.Trigram) {
		list := postings[tri]
		if n := len(list); n > 0 && list[n-1] == docID {
			return
		}
		postings[tri] = append(list, docID)
	}
	for i := 0; i <= len(content)-3; i++ {
		b0, b1, b2 := lowerASCII(content[i]), lowerASCII(content[i+1]), lowerASCII(content[i+2])
		// Skip pure whitespace trigrams; code regexes still match on non-whitespace anchors.
		if isSpaceByte(b0) && isSpaceByte(b1) && isSpaceByte(b2) {
			continue
		}
		add(trigram.MakeTrigram(b0, b1, b2))
	}
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func classifyFileLayer(filePath string, isTest bool) model.Layer {
	if isTest || testpath.IsTest(filePath) {
		return model.LayerTest
	}
	base := filepath.Base(filePath)
	if strings.HasPrefix(base, "zz_generated") || strings.HasSuffix(base, ".pb.go") || strings.HasPrefix(base, "gen_") {
		return model.LayerGenerated
	}
	return model.LayerProduction
}

func isProdScope(l model.Layer) bool {
	return l == model.LayerProduction || l == model.LayerGenerated
}

func normalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "go", "golang":
		return identity.LangGo
	case "python", "py":
		return identity.LangPython
	case "typescript", "ts":
		return identity.LangTS
	case "javascript", "js":
		return identity.LangJS
	case "rust", "rs":
		return identity.LangRust
	case "c":
		return identity.LangC
	case "cpp", "c++":
		return identity.LangCPP
	case "java":
		return identity.LangJava
	case "solidity", "sol":
		return identity.LangSol
	case "proto", "protobuf":
		return identity.LangProto
	default:
		return strings.ToLower(lang)
	}
}

func inferLangFromPath(fp string) string {
	ext := strings.ToLower(filepath.Ext(fp))
	switch ext {
	case ".go":
		return identity.LangGo
	case ".py":
		return identity.LangPython
	case ".ts", ".tsx":
		return identity.LangTS
	case ".js", ".jsx":
		return identity.LangJS
	case ".rs":
		return identity.LangRust
	case ".c", ".h":
		return identity.LangC
	case ".cc", ".cpp", ".cxx", ".hpp":
		return identity.LangCPP
	case ".java":
		return identity.LangJava
	case ".sol":
		return identity.LangSol
	case ".proto":
		return identity.LangProto
	default:
		return identity.LangGo
	}
}

func confidenceToTier(conf string) model.ProvenanceTier {
	switch types.Confidence(conf) {
	case types.ConfExtracted:
		return model.TierCompilerVerified
	case types.ConfInferred:
		return model.TierStaticFlow
	default:
		return model.TierTypeHierarchy
	}
}

func stmtNodeTypeToFactKind(nt types.NodeType) model.FactKindID {
	switch nt {
	case types.NodeCallSite:
		return model.FactCallSite
	case types.NodeIfStmt:
		return model.FactIf
	case types.NodeLoopStmt:
		return model.FactLoop
	case types.NodeSwitchStmt, types.NodeCaseClause:
		return model.FactSwitchSelect
	case types.NodeDeferStmt:
		return model.FactDefer
	case types.NodeFuncLit:
		return model.FactClosureArg
	case types.NodeReturnStmt, types.NodeBranchStmt:
		return model.FactJumpReturn
	default:
		return model.FactCallSite
	}
}

func firstSummaryLine(doc string) string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return ""
	}
	if idx := strings.IndexByte(doc, '\n'); idx >= 0 {
		doc = strings.TrimSpace(doc[:idx])
	}
	if len(doc) > 256 {
		doc = doc[:256]
	}
	return doc
}
