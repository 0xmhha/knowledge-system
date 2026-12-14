// Package knowledge implements the Wave V2-A unified knowledge ingestion
// pipeline: code chunks, multilingual doc-comment constraints, markdown
// ADRs/incidents/policies/PRs, deterministic git hunk<->symbol DAG linkage,
// and incremental drift/zombie synchronization.
package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	pkgscope "github.com/0xmhha/knowledge-system/pkg/scope"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

// SupersedeEdge represents a supersession relation detected between an older
// knowledge chunk and a newer superseding chunk.
type SupersedeEdge struct {
	OldChunkID string
	NewChunkID string
	AtUnix     int64
	RawRef     string
}

var (
	reENConstraintMarker = regexp.MustCompile(`(?i)\b(constraint|invariant|do\s+not\s+delete|never\s+delete|must\s+not|do\s+not\s+remove|rationale|workaround|adr[-#\s]*\d+)\b`)
	reCJKConstraint      = regexp.MustCompile(`주의|금지|제약|불변|이유|왜냐하면|절대|장애|制約|禁止|理由|注意|不変|障害|约束|原因|不变`)
	reConstraintNumber   = regexp.MustCompile(`(?i)(?:domain\s+)?(?:constraint|invariant)\s*#(\d+)`)
	reADRNumber          = regexp.MustCompile(`(?i)\bADR[-#\s]*(\d+)`)
	reDocIDPrefix        = regexp.MustCompile(`(?i)\b(ADR|INC|POL|POLICY|PR|RFC)[-_\s#]*0*(\d+)\b`)
)

type commentBlock struct {
	startLine int
	endLine   int
	text      string
}

// SymbolBodyHash returns the SHA-256 hex digest of sym's source lines
// [StartLine, EndLine] in content, or "" if the symbol span is invalid/empty.
func SymbolBodyHash(content []byte, offsets []uint32, sym model.Symbol) string {
	if len(content) == 0 || sym.StartLine <= 0 || sym.EndLine < sym.StartLine {
		return ""
	}
	if len(offsets) == 0 {
		offsets = sqlite.ComputeLineOffsets(content)
	}
	body := sqlite.SliceLines(content, offsets, sym.StartLine, sym.EndLine)
	if body == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// ExtractMultilingualDocConstraints scans source comments (//, ///, #, /* ... */,
// /** ... */) for EN/KO/JA/ZH rationale and constraint markers, linking matched
// comments to adjacent or narrowest enclosing symbols with role="constrains",
// provenance="deterministic", AuthorType="deterministic", RationaleSlot="constraint",
// and LinkedCodeHash=sha256(symbol body lines).
func ExtractMultilingualDocConstraints(filePath string, content []byte, symbols []model.Symbol) ([]model.VectorChunk, []model.ChunkSymbolLink) {
	if len(content) == 0 || len(symbols) == 0 {
		return nil, nil
	}

	cleanPath := filepath.ToSlash(strings.TrimSpace(filePath))
	fileSyms := filterSymbolsForFile(cleanPath, symbols)
	if len(fileSyms) == 0 {
		return nil, nil
	}

	blocks := parseMultilingualCommentBlocks(cleanPath, string(content))
	if len(blocks) == 0 {
		return nil, nil
	}

	lang := detectSourceLanguage(cleanPath, fileSyms)
	offsets := sqlite.ComputeLineOffsets(content)

	chunkMap := make(map[string]*model.VectorChunk)
	chunkSymbols := make(map[string][]string)
	var chunkOrder []string
	linkSeen := make(map[string]struct{})
	var links []model.ChunkSymbolLink

	for _, blk := range blocks {
		if !matchesConstraintMarker(blk.text) {
			continue
		}
		matchedSyms := matchSymbolsForComment(blk, fileSyms)
		if len(matchedSyms) == 0 {
			continue
		}

		chunkID, title, sourceKind := deriveConstraintIdentity(cleanPath, blk)
		primaryHash := SymbolBodyHash(content, offsets, matchedSyms[0])

		ch, exists := chunkMap[chunkID]
		if !exists {
			ch = &model.VectorChunk{
				ChunkID:        chunkID,
				SourceKind:     sourceKind,
				Language:       lang,
				Title:          title,
				BodyText:       blk.text,
				Verified:       false,
				SourcePath:     cleanPath,
				AuthorType:     "deterministic",
				RationaleSlot:  "constraint",
				LinkedCodeHash: primaryHash,
				DriftStatus:    "fresh",
			}
			chunkMap[chunkID] = ch
			chunkOrder = append(chunkOrder, chunkID)
		} else {
			ch.BodyText = mergeUniqueLines(ch.BodyText, blk.text)
			if ch.LinkedCodeHash == "" {
				ch.LinkedCodeHash = primaryHash
			}
		}

		for _, sym := range matchedSyms {
			if sym.SymbolID == "" {
				continue
			}
			label := sym.QualifiedName
			if label == "" {
				label = sym.SimpleName
			}
			if label == "" {
				label = sym.Name
			}
			if label != "" {
				chunkSymbols[chunkID] = appendUniqueString(chunkSymbols[chunkID], label)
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

	san := sanitizer.Default()
	chunks := make([]model.VectorChunk, 0, len(chunkOrder))
	for _, id := range chunkOrder {
		ch := chunkMap[id]
		ch.ContextPrefix = formatContextPrefix(cleanPath, ch.SourceKind, chunkSymbols[id])
		if sanRes := san.Scan(ch.Title + "\n" + ch.BodyText); sanRes.Blocked {
			ch.Verified = false
			ch.AuthorType = string(sanitizer.TrustQuarantinedUntrusted)
			ch.DriftStatus = string(sanitizer.TrustQuarantinedUntrusted)
		}
		chunks = append(chunks, *ch)
	}
	return chunks, links
}

func filterSymbolsForFile(cleanPath string, symbols []model.Symbol) []model.Symbol {
	out := make([]model.Symbol, 0, len(symbols))
	for _, s := range symbols {
		if s.FilePath == "" || cleanPath == "" || filepath.ToSlash(strings.TrimSpace(s.FilePath)) == cleanPath {
			out = append(out, s)
		}
	}
	return out
}

func matchesConstraintMarker(text string) bool {
	return reENConstraintMarker.MatchString(text) || reCJKConstraint.MatchString(text)
}

func parseMultilingualCommentBlocks(filePath, src string) []commentBlock {
	lines := strings.Split(src, "\n")
	allowHash := supportsHashComments(filePath)
	var blocks []commentBlock

	i := 0
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])

		// Contiguous single-line comment run (///, //, or #).
		if strings.HasPrefix(trimmed, "//") || (allowHash && strings.HasPrefix(trimmed, "#")) {
			isHash := strings.HasPrefix(trimmed, "#")
			start := i + 1
			var body []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if isHash {
					if !strings.HasPrefix(t, "#") {
						break
					}
					cleaned := strings.TrimSpace(strings.TrimPrefix(t, "#"))
					if cleaned != "" {
						body = append(body, cleaned)
					}
				} else {
					if !strings.HasPrefix(t, "//") {
						break
					}
					cleaned := stripSlashCommentPrefix(t)
					if cleaned != "" {
						body = append(body, cleaned)
					}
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

		// Block comment /* ... */ or /** ... */.
		if idx := findCommentStartOutsideQuotes(lines[i], "/*"); idx >= 0 {
			start := i + 1
			var body []string
			for i < len(lines) {
				line := lines[i]
				if start == i+1 {
					if pos := findCommentStartOutsideQuotes(line, "/*"); pos >= 0 {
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

		// Inline trailing comment (e.g., `x := f() // 주의: ...` or `x = f() # 주의: ...`).
		if pos := findCommentStartOutsideQuotes(lines[i], "//"); pos >= 0 {
			cleaned := stripSlashCommentPrefix(strings.TrimSpace(lines[i][pos:]))
			if cleaned != "" {
				blocks = append(blocks, commentBlock{
					startLine: i + 1,
					endLine:   i + 1,
					text:      cleaned,
				})
			}
		} else if allowHash {
			if pos := findCommentStartOutsideQuotes(lines[i], "#"); pos >= 0 {
				cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i][pos:]), "#"))
				if cleaned != "" {
					blocks = append(blocks, commentBlock{
						startLine: i + 1,
						endLine:   i + 1,
						text:      cleaned,
					})
				}
			}
		}

		i++
	}
	return blocks
}

func stripSlashCommentPrefix(t string) string {
	if strings.HasPrefix(t, "///") {
		return strings.TrimSpace(strings.TrimPrefix(t, "///"))
	}
	return strings.TrimSpace(strings.TrimPrefix(t, "//"))
}

func supportsHashComments(filePath string) bool {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".py", ".sh", ".bash", ".zsh", ".rb", ".yaml", ".yml", ".toml", ".pl", ".r":
		return true
	case "":
		return true
	default:
		return false
	}
}

func findCommentStartOutsideQuotes(line, token string) int {
	var quote rune
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if c == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if rune(c) == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = rune(c)
			continue
		}
		if strings.HasPrefix(line[i:], token) {
			return i
		}
	}
	return -1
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
	// pick the narrowest enclosing symbol.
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

func deriveConstraintIdentity(cleanPath string, blk commentBlock) (chunkID, title, sourceKind string) {
	if m := reConstraintNumber.FindStringSubmatch(blk.text); len(m) == 2 {
		num := m[1]
		return "domain:#" + num, "Domain Constraint #" + num, "invariant"
	}
	if m := reADRNumber.FindStringSubmatch(blk.text); len(m) == 2 {
		num := m[1]
		return "adr:#" + num, "ADR #" + num, "adr"
	}
	if cleanPath == "" {
		cleanPath = "source"
	}
	firstLine := strings.SplitN(blk.text, "\n", 2)[0]
	if len([]rune(firstLine)) > 80 {
		firstLine = string([]rune(firstLine)[:80])
	}
	return fmt.Sprintf("invariant:%s:%d", cleanPath, blk.startLine), firstLine, "invariant"
}

func detectSourceLanguage(filePath string, symbols []model.Symbol) string {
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

func mergeUniqueLines(existing, addition string) string {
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

type parsedMarkdownDoc struct {
	chunkID    string
	sourceKind string
	relPath    string
	title      string
	bodyText   string
	body       string
	meta       mdMetadata
	createdAt  int64
	validFrom  int64
}

func scanMarkdownDocs(root string) []parsedMarkdownDoc {
	return scanMarkdownDocsWithLimit(root, safefs.DefaultMaxSourceFileBytes)
}

func scanMarkdownDocsWithLimit(root string, maxBytes int64) []parsedMarkdownDoc {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	if resolved, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
		absRoot = resolved
	}
	info, err := os.Stat(absRoot)
	if err != nil || !info.IsDir() {
		return nil
	}

	var mdFiles []string
	_ = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if safefs.IsSymlinkDirEntry(d) {
			return nil
		}
		if d.IsDir() {
			if p != absRoot {
				if relFS, rErr := filepath.Rel(absRoot, p); rErr == nil {
					if pkgscope.IsArchiveOrIgnoredPath(filepath.ToSlash(relFS)) {
						return filepath.SkipDir
					}
				} else if pkgscope.IsArchiveOrIgnoredPath(d.Name()) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !safefs.IsRegularDirEntry(d) {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".md" || ext == ".markdown" {
			mdFiles = append(mdFiles, p)
		}
		return nil
	})
	if len(mdFiles) == 0 {
		return nil
	}
	sort.Strings(mdFiles)

	docs := make([]parsedMarkdownDoc, 0, len(mdFiles))
	for _, absPath := range mdFiles {
		relFS, err := filepath.Rel(absRoot, absPath)
		if err != nil {
			continue
		}
		relPath := filepath.ToSlash(relFS)
		raw, err := safefs.ReadRegularFileUnderRoot(absRoot, relPath, maxBytes)
		if err != nil {
			if errors.Is(err, safefs.ErrFileTooLarge) || errors.Is(err, safefs.ErrSymlinkOrNonRegular) || errors.Is(err, safefs.ErrPathEscape) {
				slog.Warn("knowledge: skipped unsafe or oversized markdown document", "path", relPath, "error", err)
			}
			continue
		}
		fi, lerr := os.Lstat(absPath)
		var modUnix int64
		if lerr == nil && fi.Mode().IsRegular() {
			modUnix = fi.ModTime().UTC().Unix()
		}

		meta, body := parseMarkdownMetadata(string(raw))
		sourceKind := classifyMarkdownSourceKind(relPath, meta.kind)
		title := meta.title
		if title == "" {
			title = extractFirstH1(body)
		}
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))
		}

		createdAt := meta.createdAt
		validFrom := meta.validFrom
		if validFrom == 0 && createdAt > 0 {
			validFrom = createdAt
		}
		if createdAt == 0 && validFrom > 0 {
			createdAt = validFrom
		}
		if createdAt == 0 && modUnix > 0 {
			createdAt = modUnix
			validFrom = modUnix
		}

		docs = append(docs, parsedMarkdownDoc{
			chunkID:    sourceKind + ":" + relPath,
			sourceKind: sourceKind,
			relPath:    relPath,
			title:      title,
			bodyText:   strings.TrimSpace(string(raw)),
			body:       body,
			meta:       meta,
			createdAt:  createdAt,
			validFrom:  validFrom,
		})
	}
	return docs
}

// IngestMarkdownKnowledge walks markdown files under root (ADRs, incidents,
// policies, PR notes, READMEs, etc., skipping .git/vendor/node_modules),
// parses optional frontmatter/header metadata (Created-At, Valid-From,
// Valid-Until, Supersedes, Linked-Symbols), auto-links mentioned symbols, and
// emits contextual VectorChunks, ChunkSymbolLinks, and SupersedeEdges.
func IngestMarkdownKnowledge(root string, symbols []model.Symbol) ([]model.VectorChunk, []model.ChunkSymbolLink, []SupersedeEdge) {
	docs := scanMarkdownDocs(root)
	if len(docs) == 0 {
		return nil, nil, nil
	}
	return buildMarkdownKnowledgeFromParsed(docs, symbols)
}

func buildMarkdownKnowledgeFromParsed(docs []parsedMarkdownDoc, symbols []model.Symbol) ([]model.VectorChunk, []model.ChunkSymbolLink, []SupersedeEdge) {
	if len(docs) == 0 {
		return nil, nil, nil
	}
	symIndex := buildSymbolMentionIndex(symbols)

	type pendingSupersede struct {
		newChunkID string
		sourceKind string
		atUnix     int64
		rawRef     string
	}
	type docSupersedeInfo struct {
		sourceKind  string
		quarantined bool
	}
	san := sanitizer.Default()
	chunks := make([]model.VectorChunk, 0, len(docs))
	var links []model.ChunkSymbolLink
	var pendingSupersedes []pendingSupersede
	refIndex := make(map[string]string, len(docs)*3)
	docInfoByID := make(map[string]docSupersedeInfo, len(docs))

	for _, d := range docs {
		role := markdownLinkRole(d.sourceKind)
		linkedSyms := resolveMarkdownSymbols(d.meta.linkedSymbols, d.title+"\n"+d.body, symIndex)

		symLabels := make([]string, 0, len(linkedSyms))
		linkSeen := make(map[string]struct{})
		for _, match := range linkedSyms {
			sym := match.sym
			if sym.SymbolID == "" {
				continue
			}
			label := sym.QualifiedName
			if label == "" {
				label = sym.SimpleName
			}
			if label == "" {
				label = sym.Name
			}
			if label != "" {
				symLabels = appendUniqueString(symLabels, label)
			}

			key := d.chunkID + "\x00" + sym.SymbolID + "\x00" + role
			if _, dup := linkSeen[key]; dup {
				continue
			}
			linkSeen[key] = struct{}{}
			weight := 0.9
			if match.explicit {
				weight = 1.0
			}
			links = append(links, model.ChunkSymbolLink{
				ChunkID:    d.chunkID,
				SymbolID:   sym.SymbolID,
				Role:       role,
				Weight:     weight,
				Provenance: "deterministic",
			})
		}

		ctxPrefix := formatContextPrefix(d.relPath, d.sourceKind, symLabels)
		// S-03 / ADR-04: auto-ingested Markdown ADRs/policies/invariants/incidents
		// remain unverified (TrustDeterministicUnreviewed) until human-approved via governance.
		verified := false
		authorType := "deterministic"
		driftStatus := "fresh"
		sanRes := san.Scan(d.title + "\n" + d.bodyText)
		quarantined := sanRes.Blocked || sanRes.HasControlSpoofing
		if quarantined {
			verified = false
			authorType = string(sanitizer.TrustQuarantinedUntrusted)
			driftStatus = string(sanitizer.TrustQuarantinedUntrusted)
		}

		chunks = append(chunks, model.VectorChunk{
			ChunkID:       d.chunkID,
			SourceKind:    d.sourceKind,
			Language:      "markdown",
			Title:         d.title,
			BodyText:      d.bodyText,
			Verified:      verified,
			CreatedAt:     d.createdAt,
			ContextPrefix: ctxPrefix,
			SourcePath:    d.relPath,
			ValidFrom:     d.validFrom,
			ValidUntil:    d.meta.validUntil,
			RecordedAt:    d.createdAt,
			AuthorType:    authorType,
			RationaleSlot: markdownRationaleSlot(d.sourceKind),
			DriftStatus:   driftStatus,
		})

		docInfoByID[d.chunkID] = docSupersedeInfo{
			sourceKind:  d.sourceKind,
			quarantined: quarantined,
		}
		if quarantined {
			// RR-B05: quarantined documents MUST NOT register alias targets or emit supersedes edges.
			continue
		}

		registerDocRefAliases(refIndex, d.chunkID, d.relPath, d.title)

		if d.sourceKind == "decision" {
			// RR-B05: deterministic ingestion never emits supersedes edges from decision docs.
			continue
		}
		supAt := d.validFrom
		if supAt == 0 {
			supAt = time.Now().UTC().Unix()
		}
		for _, ref := range d.meta.supersedes {
			pendingSupersedes = append(pendingSupersedes, pendingSupersede{
				newChunkID: d.chunkID,
				sourceKind: d.sourceKind,
				atUnix:     supAt,
				rawRef:     ref,
			})
		}
	}

	var edges []SupersedeEdge
	edgeSeen := make(map[string]struct{})
	for _, p := range pendingSupersedes {
		oldID := resolveDocRef(refIndex, p.rawRef)
		if oldID != "" {
			oldInfo, ok := docInfoByID[oldID]
			if !ok || oldInfo.quarantined || oldInfo.sourceKind != p.sourceKind || isProtectedDocSupersedeTarget(oldID, oldInfo.sourceKind) {
				continue
			}
		} else {
			candidate := strings.TrimSpace(p.rawRef)
			if !isExplicitSameKindDocTarget(candidate, p.sourceKind) {
				continue
			}
			oldID = candidate
		}
		if oldID == "" || oldID == p.newChunkID {
			continue
		}
		key := oldID + "\x00" + p.newChunkID
		if _, dup := edgeSeen[key]; dup {
			continue
		}
		edgeSeen[key] = struct{}{}
		edges = append(edges, SupersedeEdge{
			OldChunkID: oldID,
			NewChunkID: p.newChunkID,
			AtUnix:     p.atUnix,
			RawRef:     p.rawRef,
		})
	}

	return chunks, links, edges
}

func isProtectedDocSupersedeTarget(chunkID, sourceKind string) bool {
	lowID := strings.ToLower(strings.TrimSpace(chunkID))
	lowKind := strings.ToLower(strings.TrimSpace(sourceKind))
	if lowKind == "decision" || lowKind == "code" || lowKind == "commit" || lowKind == "summary" {
		return true
	}
	for _, prefix := range []string{"decision:", "dec:", "code:", "commit:", "domain:", "system:"} {
		if strings.HasPrefix(lowID, prefix) {
			return true
		}
	}
	return false
}

func isExplicitSameKindDocTarget(candidate, newSourceKind string) bool {
	if candidate == "" || len(candidate) > 256 {
		return false
	}
	lowKind := strings.ToLower(strings.TrimSpace(newSourceKind))
	if lowKind == "" || isProtectedDocSupersedeTarget(candidate, lowKind) {
		return false
	}
	for i := 0; i < len(candidate); i++ {
		b := candidate[i]
		if b <= 0x20 || b == 0x7f {
			return false
		}
	}
	return strings.HasPrefix(strings.ToLower(candidate), lowKind+":")
}

type mdMetadata struct {
	kind          string
	title         string
	createdAt     int64
	validFrom     int64
	validUntil    *int64
	supersedes    []string
	linkedSymbols []string
}

func parseMarkdownMetadata(raw string) (mdMetadata, string) {
	var meta mdMetadata
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")

	bodyStart := 0
	// 1. Parse optional YAML frontmatter block (`---` ... `---`).
	if len(lines) >= 3 && strings.TrimSpace(lines[0]) == "---" {
		endIdx := -1
		for i := 1; i < len(lines); i++ {
			t := strings.TrimSpace(lines[i])
			if t == "---" || t == "..." {
				endIdx = i
				break
			}
		}
		if endIdx > 0 {
			parseMetadataLines(lines[1:endIdx], &meta)
			bodyStart = endIdx + 1
		}
	}

	// 2. Parse optional header-style lines in preamble (first ~30 lines of body
	// or until first non-metadata content section after headers).
	scanEnd := bodyStart + 35
	if scanEnd > len(lines) {
		scanEnd = len(lines)
	}
	for i := bodyStart; i < scanEnd; i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "```") {
			break
		}
		applyMetadataLine(line, &meta)
	}

	body := strings.Join(lines[bodyStart:], "\n")
	return meta, body
}

func parseMetadataLines(lines []string, meta *mdMetadata) {
	var currentListKey string
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			currentListKey = ""
			continue
		}
		if strings.HasPrefix(trimmed, "- ") && currentListKey != "" {
			item := cleanMetaValue(strings.TrimPrefix(trimmed, "- "))
			applyKeyValue(currentListKey, item, meta)
			continue
		}
		k, v, ok := splitMetadataKV(trimmed)
		if !ok {
			currentListKey = ""
			continue
		}
		if v == "" {
			currentListKey = k
			continue
		}
		currentListKey = ""
		applyKeyValue(k, v, meta)
	}
}

func applyMetadataLine(line string, meta *mdMetadata) {
	// Strip markdown list bullet (`- ` / `* `) or blockquote (`> `) and bold markers.
	cleaned := strings.TrimSpace(line)
	cleaned = strings.TrimPrefix(cleaned, ">")
	cleaned = strings.TrimSpace(cleaned)
	cleaned = strings.TrimPrefix(cleaned, "- ")
	cleaned = strings.TrimPrefix(cleaned, "* ")
	cleaned = strings.ReplaceAll(cleaned, "**", "")
	k, v, ok := splitMetadataKV(cleaned)
	if !ok || v == "" {
		return
	}
	applyKeyValue(k, v, meta)
}

func splitMetadataKV(line string) (string, string, bool) {
	idx := strings.IndexByte(line, ':')
	if idx <= 0 {
		return "", "", false
	}
	rawKey := strings.TrimSpace(line[:idx])
	if rawKey == "" || strings.ContainsAny(rawKey, "/\\()") {
		return "", "", false
	}
	key := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(rawKey, "_", "-"), " ", "-"))
	val := strings.TrimSpace(line[idx+1:])
	return key, val, true
}

func applyKeyValue(key, val string, meta *mdMetadata) {
	switch key {
	case "kind", "source-kind", "type":
		if meta.kind == "" {
			meta.kind = strings.ToLower(cleanMetaValue(val))
		}
	case "title":
		if meta.title == "" {
			meta.title = cleanMetaValue(val)
		}
	case "created-at", "created", "date":
		if ts, ok := parseFlexibleTimestamp(cleanMetaValue(val)); ok && meta.createdAt == 0 {
			meta.createdAt = ts
		}
	case "valid-from":
		if ts, ok := parseFlexibleTimestamp(cleanMetaValue(val)); ok && meta.validFrom == 0 {
			meta.validFrom = ts
		}
	case "valid-until":
		if ts, ok := parseFlexibleTimestamp(cleanMetaValue(val)); ok && meta.validUntil == nil {
			meta.validUntil = &ts
		}
	case "supersedes":
		for _, item := range splitMetaList(val) {
			if item != "" {
				meta.supersedes = appendUniqueString(meta.supersedes, item)
			}
		}
	case "linked-symbols", "symbols":
		for _, item := range splitMetaList(val) {
			if item != "" {
				meta.linkedSymbols = appendUniqueString(meta.linkedSymbols, item)
			}
		}
	}
}

func splitMetaList(val string) []string {
	v := strings.TrimSpace(val)
	v = strings.TrimPrefix(v, "[")
	v = strings.TrimSuffix(v, "]")
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		c := cleanMetaValue(p)
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

func cleanMetaValue(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"'`+"`")
	return strings.TrimSpace(s)
}

func parseFlexibleTimestamp(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}
	layouts := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Unix(), true
		}
	}
	return 0, false
}

func extractFirstH1(body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			title := strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			if title != "" {
				return title
			}
		}
	}
	return ""
}

func classifyMarkdownSourceKind(relPath, explicitKind string) string {
	switch explicitKind {
	case "adr", "incident", "policy", "pr", "invariant", "decision", "doc":
		return explicitKind
	}
	lowerPath := strings.ToLower(filepath.ToSlash(relPath))
	base := strings.ToLower(filepath.Base(lowerPath))

	switch {
	case strings.Contains(lowerPath, "/adr/") || strings.Contains(lowerPath, "/adrs/") ||
		strings.HasPrefix(base, "adr-") || strings.HasPrefix(base, "adr_"):
		return "adr"
	case strings.Contains(lowerPath, "/incident") ||
		strings.HasPrefix(base, "inc-") || strings.HasPrefix(base, "inc_") || strings.HasPrefix(base, "incident"):
		return "incident"
	case strings.Contains(lowerPath, "/policy") || strings.Contains(lowerPath, "/policies") ||
		strings.HasPrefix(base, "policy-") || strings.HasPrefix(base, "policy_"):
		return "policy"
	case strings.Contains(lowerPath, "/pr/") || strings.Contains(lowerPath, "/prs/") ||
		strings.HasPrefix(base, "pr-") || strings.HasPrefix(base, "pr_"):
		return "pr"
	case strings.Contains(lowerPath, "/invariant"):
		return "invariant"
	case strings.Contains(lowerPath, "/decision"):
		return "decision"
	default:
		return "doc"
	}
}

func markdownLinkRole(sourceKind string) string {
	switch sourceKind {
	case "policy", "invariant":
		return "constrains"
	case "adr", "decision", "pr", "incident":
		return "motivates"
	default:
		return "describes"
	}
}

func markdownRationaleSlot(sourceKind string) string {
	switch sourceKind {
	case "policy", "invariant":
		return "constraint"
	case "incident":
		return "incident"
	case "adr", "decision", "pr":
		return "goal"
	default:
		return "summary"
	}
}

type anchoredNameCandidate struct {
	rank    int
	name    string
	anchor2 string
	isQName bool
}

type symbolMentionIndex struct {
	byID              map[string]model.Symbol
	byQName           map[string][]model.Symbol
	bySimple          map[string][]model.Symbol
	autoByQName       map[string][]model.Symbol
	autoBySimple      map[string][]model.Symbol
	pureIdentTopLevel map[string]bool
	names             []string
	pureIdentRank     map[string]int
	anchoredByTok     map[string][]anchoredNameCandidate
	noAnchorCands     []anchoredNameCandidate
}

type matchedSymbol struct {
	sym      model.Symbol
	explicit bool
}

// bareSymbolStopWords contains common English and programming words that cause
// false-positive symbol linking across unrelated Markdown documentation when
// matched as bare unqualified identifiers. Explicit Linked-Symbols references
// and qualified mentions (e.g. Record.name, OrderService.Process) are exempt.
var bareSymbolStopWords = map[string]struct{}{
	"name": {}, "body": {}, "lines": {}, "line": {}, "type": {}, "data": {}, "error": {},
	"value": {}, "index": {}, "state": {}, "count": {}, "items": {}, "result": {},
	"input": {}, "output": {}, "config": {}, "status": {}, "entry": {}, "field": {},
	"token": {}, "match": {}, "query": {}, "limit": {}, "check": {}, "build": {},
	"parse": {}, "write": {}, "close": {}, "start": {}, "valid": {}, "bytes": {},
	"nodes": {}, "edges": {}, "files": {}, "paths": {}, "score": {}, "level": {},
	"order": {}, "flags": {}, "layer": {}, "group": {}, "scope": {}, "table": {},
	"store": {}, "cache": {}, "merge": {}, "split": {}, "clone": {}, "clean": {},
	"fresh": {}, "drift": {}, "links": {}, "chunk": {}, "title": {}, "notes": {},
	"label": {}, "event": {}, "phase": {}, "stage": {}, "specs": {}, "rules": {},
	"tests": {}, "mocks": {}, "kind": {}, "path": {}, "file": {}, "text": {},
	"size": {}, "time": {}, "mode": {}, "code": {}, "info": {}, "list": {},
	"root": {}, "base": {}, "next": {}, "prev": {}, "head": {}, "tail": {},
	"init": {}, "open": {}, "read": {}, "save": {}, "load": {}, "send": {},
	"recv": {}, "wait": {}, "stop": {}, "run": {}, "get": {}, "set": {},
	"add": {}, "put": {}, "del": {}, "new": {}, "len": {}, "cap": {},
	"key": {}, "val": {}, "src": {}, "dst": {}, "err": {}, "ctx": {},
	"cfg": {}, "req": {}, "res": {}, "msg": {}, "tag": {}, "ver": {},
	"gen": {}, "sum": {}, "max": {}, "min": {}, "avg": {}, "top": {},
	"ids": {}, "idx": {}, "map": {}, "doc": {}, "ref": {}, "sym": {},
	"pkg": {}, "var": {}, "def": {}, "end": {}, "dir": {}, "raw": {},
	"out": {}, "buf": {}, "fmt": {}, "log": {}, "opt": {}, "arg": {},
	"ret": {}, "row": {}, "col": {}, "pos": {}, "num": {}, "str": {},
	"int": {}, "bit": {}, "hex": {}, "url": {}, "uri": {}, "api": {},
	"rpc": {}, "sql": {}, "cmd": {}, "cli": {}, "mcp": {}, "git": {},
	"sha": {}, "pid": {}, "uid": {}, "env": {}, "pwd": {}, "tmp": {},
	"bin": {}, "lib": {}, "app": {}, "web": {}, "css": {}, "ast": {},
	"ssa": {}, "vta": {}, "cha": {}, "mro": {}, "lsp": {}, "fts": {},
	"knn": {}, "rrf": {}, "mrl": {}, "default": {}, "handler": {}, "service": {},
	"context": {}, "options": {}, "request": {}, "response": {}, "version": {},
	"summary": {}, "message": {}, "content": {}, "headers": {}, "payload": {},
	"records": {}, "targets": {}, "sources": {}, "changes": {}, "updates": {},
	"deletes": {}, "creates": {}, "reports": {}, "metrics": {}, "results": {},
	"details": {}, "objects": {}, "methods": {}, "structs": {}, "package": {},
	"imports": {}, "exports": {}, "modules": {}, "process": {}, "threads": {},
	"workers": {}, "clients": {}, "servers": {}, "storage": {}, "adapter": {},
	"wrapper": {}, "builder": {}, "manager": {}, "factory": {}, "boolean": {},
	"integer": {}, "strings": {}, "numbers": {}, "buffers": {}, "streams": {},
	"readers": {}, "writers": {}, "folders": {}, "archive": {}, "testing": {},
	"fixture": {}, "example": {}, "samples": {}, "comment": {}, "section": {},
	"heading": {}, "pattern": {}, "matched": {}, "pending": {}, "current": {},
	"updated": {}, "deleted": {}, "created": {}, "skipped": {}, "ignored": {},
	"enabled": {}, "disable": {}, "warning": {}, "failure": {}, "success": {},
	"unknown": {}, "invalid": {}, "missing": {}, "timeout": {}, "retries": {},
	"backoff": {}, "latency": {}, "seconds": {}, "minutes": {}, "percent": {},
	"average": {}, "minimum": {}, "maximum": {}, "pointer": {}, "channel": {},
	"counter": {},
}

func isBareSymbolStopWord(s string) bool {
	if s == "" {
		return false
	}
	_, ok := bareSymbolStopWords[strings.ToLower(s)]
	return ok
}

func isAllLowerASCII(s string) bool {
	if s == "" {
		return false
	}
	hasLetter := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 'A' && b <= 'Z' {
			return false
		}
		if b >= 'a' && b <= 'z' {
			hasLetter = true
		}
	}
	return hasLetter
}

func hasClosureFuncSegment(s string) bool {
	idx := 0
	for {
		pos := strings.Index(s[idx:], ".func")
		if pos < 0 {
			return false
		}
		after := idx + pos + len(".func")
		if after < len(s) && s[after] >= '0' && s[after] <= '9' {
			return true
		}
		idx = idx + pos + 1
	}
}

func isAnonymousOrLocalSymbol(s model.Symbol) bool {
	if strings.ContainsAny(s.SymbolID, "@$") || strings.ContainsAny(s.QualifiedName, "@$") {
		return true
	}
	if hasClosureFuncSegment(s.SymbolID) || hasClosureFuncSegment(s.QualifiedName) {
		return true
	}
	if s.Name == "_" || s.SimpleName == "_" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(s.LangKind)) {
	case "localvar", "anonymousfunc", "closure", "parameter",
		"go blank variable", "go anonymous struct field":
		return true
	}
	return false
}

func isTopLevelBareSymbol(s model.Symbol) bool {
	if isAnonymousOrLocalSymbol(s) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s.Kind)) {
	case "field", "parameter", "param", "local", "property", "member",
		"enum_member", "variable", "var", "constant", "const":
		return false
	}
	return true
}

func extractShortQualifiedAliases(qname string) []string {
	colon := strings.LastIndexByte(qname, ':')
	if colon < 0 || colon+1 >= len(qname) {
		return nil
	}
	mod := qname[:colon]
	symPart := qname[colon+1:]
	var aliases []string
	if strings.HasPrefix(symPart, "(*") {
		if end := strings.Index(symPart, ")."); end > 2 {
			aliases = append(aliases, symPart[2:end]+"."+symPart[end+2:])
		}
	} else if strings.Contains(symPart, ".") {
		aliases = append(aliases, symPart)
	}
	if isPureIdent(symPart) && mod != "" {
		pkgBase := mod
		if slash := strings.LastIndexByte(mod, '/'); slash >= 0 {
			pkgBase = mod[slash+1:]
		}
		if isPureIdent(pkgBase) {
			aliases = append(aliases, pkgBase+"."+symPart)
		}
	}
	return aliases
}

func isBareAutoMentionAllowed(name string, isBackticked, isTopLevel bool) bool {
	if isBareSymbolStopWord(name) {
		return false
	}
	if isBackticked {
		return true
	}
	if len(name) < 3 {
		return false
	}
	if len(name) < 5 && isAllLowerASCII(name) && !isTopLevel {
		return false
	}
	return true
}

func buildSymbolMentionIndex(symbols []model.Symbol) symbolMentionIndex {
	idx := symbolMentionIndex{
		byID:              make(map[string]model.Symbol, len(symbols)),
		byQName:           make(map[string][]model.Symbol, len(symbols)),
		bySimple:          make(map[string][]model.Symbol, len(symbols)),
		autoByQName:       make(map[string][]model.Symbol, len(symbols)),
		autoBySimple:      make(map[string][]model.Symbol, len(symbols)),
		pureIdentTopLevel: make(map[string]bool, len(symbols)),
	}
	nameSeen := make(map[string]struct{})
	addAutoName := func(name string) {
		if name == "" {
			return
		}
		if _, ok := nameSeen[name]; !ok {
			nameSeen[name] = struct{}{}
			idx.names = append(idx.names, name)
		}
	}
	for _, s := range symbols {
		if s.SymbolID == "" || s.Kind == "file" || s.Kind == "module" {
			continue
		}
		idx.byID[s.SymbolID] = s
		isLocal := isAnonymousOrLocalSymbol(s)
		var qAliases []string
		if s.QualifiedName != "" {
			idx.byQName[s.QualifiedName] = append(idx.byQName[s.QualifiedName], s)
			if !isLocal {
				idx.autoByQName[s.QualifiedName] = append(idx.autoByQName[s.QualifiedName], s)
				addAutoName(s.QualifiedName)
				qAliases = extractShortQualifiedAliases(s.QualifiedName)
				for _, alias := range qAliases {
					if alias != s.QualifiedName {
						idx.byQName[alias] = append(idx.byQName[alias], s)
						idx.autoByQName[alias] = append(idx.autoByQName[alias], s)
						addAutoName(alias)
					}
				}
			}
		}
		simple := s.SimpleName
		if simple == "" {
			simple = s.Name
		}
		if simple != "" {
			idx.bySimple[simple] = append(idx.bySimple[simple], s)
			if !isLocal {
				idx.autoBySimple[simple] = append(idx.autoBySimple[simple], s)
				addAutoName(simple)
				if isTopLevelBareSymbol(s) {
					idx.pureIdentTopLevel[simple] = true
				}
			}
		}
	}
	sort.Slice(idx.names, func(i, j int) bool {
		if len(idx.names[i]) != len(idx.names[j]) {
			return len(idx.names[i]) > len(idx.names[j])
		}
		return idx.names[i] < idx.names[j]
	})

	// Build O(|text|) lookup structures for resolveMarkdownSymbols:
	// - pureIdentRank: exact O(1) lookup for pure [A-Za-z0-9_]+ names
	// - anchoredByTok: dual rarest-token anchor index for composite/qualified names
	//   (mathematically lossless: any containsIdentifier match must contain every
	//   maximal [A-Za-z0-9_]+ run of name as a maximal token in text).
	idx.pureIdentRank = make(map[string]int, len(idx.names)/2)
	type compositeEntry struct {
		rank int
		name string
		runs []string
	}
	var composites []compositeEntry
	runFreq := make(map[string]int)

	for rank, name := range idx.names {
		if isPureIdent(name) {
			idx.pureIdentRank[name] = rank
			continue
		}
		runs := extractUniqueIdentRuns(name)
		if len(runs) == 0 {
			idx.noAnchorCands = append(idx.noAnchorCands, anchoredNameCandidate{
				rank:    rank,
				name:    name,
				isQName: strings.ContainsAny(name, ".:/"),
			})
			continue
		}
		for _, r := range runs {
			runFreq[r]++
		}
		composites = append(composites, compositeEntry{rank: rank, name: name, runs: runs})
	}

	if len(composites) > 0 {
		idx.anchoredByTok = make(map[string][]anchoredNameCandidate, len(runFreq))
		for _, c := range composites {
			// Pick the 1st and (optional) 2nd rarest maximal ident runs as anchors.
			best1, best2 := "", ""
			better := func(a, b string) bool {
				if b == "" {
					return true
				}
				fa, fb := runFreq[a], runFreq[b]
				if fa != fb {
					return fa < fb
				}
				if len(a) != len(b) {
					return len(a) > len(b)
				}
				return a < b
			}
			for _, r := range c.runs {
				if better(r, best1) {
					best2 = best1
					best1 = r
				} else if better(r, best2) {
					best2 = r
				}
			}
			idx.anchoredByTok[best1] = append(idx.anchoredByTok[best1], anchoredNameCandidate{
				rank:    c.rank,
				name:    c.name,
				anchor2: best2,
				isQName: strings.ContainsAny(c.name, ".:/"),
			})
		}
	}

	return idx
}

func resolveMarkdownSymbols(explicitRefs []string, text string, idx symbolMentionIndex) []matchedSymbol {
	seen := make(map[string]int)
	var out []matchedSymbol
	add := func(sym model.Symbol, explicit bool) {
		if sym.SymbolID == "" {
			return
		}
		if pos, ok := seen[sym.SymbolID]; ok {
			if explicit {
				out[pos].explicit = true
			}
			return
		}
		seen[sym.SymbolID] = len(out)
		out = append(out, matchedSymbol{sym: sym, explicit: explicit})
	}

	for _, ref := range explicitRefs {
		if sym, ok := idx.byID[ref]; ok {
			add(sym, true)
			continue
		}
		for _, sym := range idx.byQName[ref] {
			add(sym, true)
		}
		for _, sym := range idx.bySimple[ref] {
			add(sym, true)
		}
	}

	// Single O(|text|) pass extracting all unique maximal [A-Za-z0-9_]+ tokens
	// and whether each appeared directly wrapped in backticks (`tok`).
	textTokens := extractTextIdentTokens(text)
	var matchedRanks []int

	for tok, isBackticked := range textTokens {
		if rank, ok := idx.pureIdentRank[tok]; ok {
			if isBareAutoMentionAllowed(tok, isBackticked, idx.pureIdentTopLevel[tok]) {
				matchedRanks = append(matchedRanks, rank)
			}
		}
		if cands, ok := idx.anchoredByTok[tok]; ok {
			for _, cand := range cands {
				if cand.anchor2 != "" {
					if _, ok2 := textTokens[cand.anchor2]; !ok2 {
						continue
					}
				}
				if !cand.isQName {
					bt := strings.Contains(text, "`"+cand.name+"`")
					if !isBareAutoMentionAllowed(cand.name, bt, idx.pureIdentTopLevel[cand.name]) {
						continue
					}
				}
				if containsIdentifier(text, cand.name) {
					matchedRanks = append(matchedRanks, cand.rank)
				}
			}
		}
	}

	for _, cand := range idx.noAnchorCands {
		if !cand.isQName {
			bt := strings.Contains(text, "`"+cand.name+"`")
			if !isBareAutoMentionAllowed(cand.name, bt, idx.pureIdentTopLevel[cand.name]) {
				continue
			}
		}
		if containsIdentifier(text, cand.name) {
			matchedRanks = append(matchedRanks, cand.rank)
		}
	}

	sort.Ints(matchedRanks)
	for _, rank := range matchedRanks {
		name := idx.names[rank]
		isQName := strings.ContainsAny(name, ".:/")
		for _, sym := range idx.autoByQName[name] {
			add(sym, false)
		}
		if !isQName {
			for _, sym := range idx.autoBySimple[name] {
				add(sym, false)
			}
		}
	}

	return out
}

func isPureIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isIdentChar(s[i]) {
			return false
		}
	}
	return true
}

func extractUniqueIdentRuns(s string) []string {
	var runs []string
	var seen map[string]struct{}
	n := len(s)
	i := 0
	for i < n {
		if !isIdentChar(s[i]) {
			i++
			continue
		}
		start := i
		for i < n && isIdentChar(s[i]) {
			i++
		}
		tok := s[start:i]
		if len(runs) == 0 {
			runs = append(runs, tok)
			continue
		}
		if seen == nil {
			if runs[0] == tok {
				continue
			}
			seen = map[string]struct{}{runs[0]: {}, tok: {}}
			runs = append(runs, tok)
			continue
		}
		if _, dup := seen[tok]; !dup {
			seen[tok] = struct{}{}
			runs = append(runs, tok)
		}
	}
	return runs
}

func extractTextIdentTokens(text string) map[string]bool {
	n := len(text)
	tokens := make(map[string]bool, 64)
	i := 0
	for i < n {
		if !isIdentChar(text[i]) {
			i++
			continue
		}
		start := i
		for i < n && isIdentChar(text[i]) {
			i++
		}
		tok := text[start:i]
		bt := start > 0 && i < n && text[start-1] == '`' && text[i] == '`'
		if prev, exists := tokens[tok]; !exists || (bt && !prev) {
			tokens[tok] = bt
		}
	}
	return tokens
}

func containsIdentifier(text, ident string) bool {
	if ident == "" || text == "" {
		return false
	}
	offset := 0
	for {
		pos := strings.Index(text[offset:], ident)
		if pos < 0 {
			return false
		}
		abs := offset + pos
		end := abs + len(ident)
		leftOK := abs == 0 || !isIdentChar(text[abs-1])
		rightOK := end == len(text) || !isIdentChar(text[end])
		if leftOK && rightOK {
			return true
		}
		offset = abs + 1
	}
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func registerDocRefAliases(idx map[string]string, chunkID, relPath, title string) {
	addAlias := func(alias string) {
		norm := normalizeDocRefKey(alias)
		if norm != "" {
			if _, exists := idx[norm]; !exists {
				idx[norm] = chunkID
			}
		}
	}
	addAlias(chunkID)
	addAlias(relPath)
	base := filepath.Base(relPath)
	addAlias(base)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	addAlias(stem)
	addAlias(title)

	for _, m := range reDocIDPrefix.FindAllStringSubmatch(base+" "+title, -1) {
		if len(m) == 3 {
			prefix := strings.ToUpper(m[1])
			num := m[2]
			addAlias(prefix + "-" + num)
			if padded, err := strconv.Atoi(num); err == nil {
				addAlias(fmt.Sprintf("%s-%03d", prefix, padded))
				addAlias(fmt.Sprintf("%s:#%d", strings.ToLower(prefix), padded))
			}
		}
	}
}

func resolveDocRef(idx map[string]string, ref string) string {
	norm := normalizeDocRefKey(ref)
	if id, ok := idx[norm]; ok {
		return id
	}
	if m := reDocIDPrefix.FindStringSubmatch(ref); len(m) == 3 {
		key := normalizeDocRefKey(m[1] + "-" + m[2])
		if id, ok := idx[key]; ok {
			return id
		}
	}
	return ""
}

func normalizeDocRefKey(s string) string {
	s = cleanMetaValue(s)
	s = strings.TrimSuffix(s, ".md")
	s = strings.TrimSuffix(s, ".markdown")
	return strings.ToLower(strings.TrimSpace(s))
}

func formatContextPrefix(relPath, kind string, symNames []string) string {
	parts := make([]string, 0, 3)
	if relPath != "" {
		parts = append(parts, "path: "+relPath)
	}
	if kind != "" {
		parts = append(parts, "kind: "+kind)
	}
	if len(symNames) > 0 {
		limit := len(symNames)
		if limit > 8 {
			limit = 8
		}
		parts = append(parts, "symbols: "+strings.Join(symNames[:limit], ", "))
	}
	return strings.Join(parts, " | ")
}

func appendUniqueString(slice []string, item string) []string {
	for _, existing := range slice {
		if existing == item {
			return slice
		}
	}
	return append(slice, item)
}

// TrustTierForChunk maps a VectorChunk's provenance and quarantine metadata to
// a security TrustTier.
func TrustTierForChunk(ch model.VectorChunk) sanitizer.TrustTier {
	if ch.DriftStatus == string(sanitizer.TrustQuarantinedUntrusted) {
		return sanitizer.TrustQuarantinedUntrusted
	}
	switch ch.AuthorType {
	case "human_verified":
		return sanitizer.TrustHumanVerified
	case "quarantined_untrusted":
		return sanitizer.TrustQuarantinedUntrusted
	case "llm_proposed", "llm_proposed_quarantined":
		return sanitizer.TrustLLMProposedQuarantined
	case "compiler_verified":
		return sanitizer.TrustCompilerVerified
	case "deterministic":
		return sanitizer.TrustDeterministicUnreviewed
	default:
		if ch.Verified {
			return sanitizer.TrustHumanVerified
		}
		return sanitizer.TrustDeterministicUnreviewed
	}
}
