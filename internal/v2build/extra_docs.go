package v2build

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/0xmhha/knowledge-system/internal/knowledge"
	"github.com/0xmhha/knowledge-system/internal/storage/vector"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	v2sqlite "github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

type extraDocsStats struct {
	chunks     int
	links      int
	superseded int
}

func ingestExtraDocs(
	ctx context.Context,
	v2Store *v2sqlite.Store,
	bridge *vector.Bridge,
	absSrc string,
	viewGen int64,
	extraDocs []string,
) (extraDocsStats, error) {
	var stats extraDocsStats
	if len(extraDocs) == 0 {
		return stats, nil
	}

	var symbols []model.Symbol
	if viewGen > 0 {
		loaded, err := v2Store.ListSymbols(viewGen)
		if err != nil {
			return stats, fmt.Errorf("extra-docs list symbols: %w", err)
		}
		symbols = loaded
	}

	san := sanitizer.Default()
	seenRoots := make(map[string]struct{}, len(extraDocs))
	var allChunks []model.VectorChunk
	var allLinks []model.ChunkSymbolLink
	var allSupEdges []knowledge.SupersedeEdge

	for _, rawEntry := range extraDocs {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			return stats, fmt.Errorf("extra-docs path must not be empty")
		}
		absPath, err := filepath.Abs(entry)
		if err != nil {
			return stats, fmt.Errorf("extra-docs %q: %w", entry, err)
		}
		linfo, err := os.Lstat(absPath)
		if err != nil {
			return stats, fmt.Errorf("extra-docs %q: %w", entry, err)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return stats, fmt.Errorf("extra-docs %q: %w", entry, safefs.ErrSymlinkOrNonRegular)
		}

		if linfo.IsDir() {
			resolvedDir := absPath
			if r, rerr := filepath.EvalSymlinks(absPath); rerr == nil {
				resolvedDir = r
			}
			if absSrc != "" && resolvedDir == absSrc {
				continue
			}
			if _, dup := seenRoots[resolvedDir]; dup {
				continue
			}
			seenRoots[resolvedDir] = struct{}{}

			chunks, links, supEdges := knowledge.IngestMarkdownKnowledge(resolvedDir, symbols)
			rootTag := shortSHA256Hex(resolvedDir)
			idMap := make(map[string]string, len(chunks))
			for i := range chunks {
				oldID := chunks[i].ChunkID
				newID := fmt.Sprintf("extra:%s:%s", rootTag, oldID)
				idMap[oldID] = newID
				chunks[i].ChunkID = newID
				chunks[i].Verified = false
			}
			for i := range links {
				if mapped, ok := idMap[links[i].ChunkID]; ok {
					links[i].ChunkID = mapped
				}
			}
			for _, edge := range supEdges {
				oldID, okOld := idMap[edge.OldChunkID]
				newID, okNew := idMap[edge.NewChunkID]
				if okOld && okNew && oldID != newID {
					edge.OldChunkID = oldID
					edge.NewChunkID = newID
					allSupEdges = append(allSupEdges, edge)
				}
			}
			allChunks = append(allChunks, chunks...)
			allLinks = append(allLinks, links...)
			continue
		}

		if !linfo.Mode().IsRegular() {
			return stats, fmt.Errorf("extra-docs %q: %w", entry, safefs.ErrSymlinkOrNonRegular)
		}
		canonPath := absPath
		if rDir, rerr := filepath.EvalSymlinks(filepath.Dir(absPath)); rerr == nil {
			canonPath = filepath.Join(rDir, filepath.Base(absPath))
		}
		if _, dup := seenRoots[canonPath]; dup {
			continue
		}
		seenRoots[canonPath] = struct{}{}

		ch, err := buildSingleExtraDocChunk(canonPath, absSrc, linfo.ModTime().UTC().Unix(), san)
		if err != nil {
			return stats, err
		}
		allChunks = append(allChunks, ch)
	}

	if len(allChunks) == 0 && len(allLinks) == 0 {
		return stats, nil
	}

	for start := 0; start < len(allChunks); start += standaloneDocsBatchSize {
		end := start + standaloneDocsBatchSize
		if end > len(allChunks) {
			end = len(allChunks)
		}
		var batchLinks []model.ChunkSymbolLink
		if end == len(allChunks) {
			batchLinks = allLinks
		}
		if err := bridge.IndexChunks(ctx, allChunks[start:end], batchLinks); err != nil {
			return stats, fmt.Errorf("index extra doc chunks [%d:%d]: %w", start, end, err)
		}
	}
	if len(allChunks) == 0 && len(allLinks) > 0 {
		if err := bridge.IndexChunks(ctx, nil, allLinks); err != nil {
			return stats, fmt.Errorf("index extra doc links: %w", err)
		}
	}

	for _, edge := range allSupEdges {
		if err := v2Store.SupersedeVectorChunk(edge.OldChunkID, edge.NewChunkID, edge.AtUnix); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return stats, fmt.Errorf("supersede extra doc %q -> %q: %w", edge.OldChunkID, edge.NewChunkID, err)
		}
		stats.superseded++
	}

	stats.chunks = len(allChunks)
	stats.links = len(allLinks)
	return stats, nil
}

func buildSingleExtraDocChunk(absPath, absSrc string, modUnix int64, san *sanitizer.Sanitizer) (model.VectorChunk, error) {
	ext := strings.ToLower(filepath.Ext(absPath))
	switch ext {
	case ".md", ".markdown", ".txt":
	default:
		return model.VectorChunk{}, fmt.Errorf("extra-docs %q: unsupported extension %q (expected .md, .markdown, or .txt)", absPath, ext)
	}
	raw, err := safefs.ReadRegularFileBounded(absPath, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return model.VectorChunk{}, fmt.Errorf("extra-docs %q: %w", absPath, err)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return model.VectorChunk{}, fmt.Errorf("extra-docs %q: binary NUL byte refused", absPath)
	}

	relPath := filepath.Base(absPath)
	if absSrc != "" {
		if rel, rerr := filepath.Rel(absSrc, absPath); rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			relPath = filepath.ToSlash(rel)
		}
	}
	bodyText := strings.TrimSpace(string(raw))
	sourceKind := classifyExtraDocKind(relPath)
	title := extractExtraDocTitle(bodyText, filepath.Base(absPath))

	// S-03 / ADR-04: extra docs remain unverified until human-approved via governance.
	authorType := "deterministic"
	driftStatus := "fresh"
	if sanRes := san.Scan(title + "\n" + bodyText); sanRes.Blocked || sanRes.HasControlSpoofing {
		authorType = string(sanitizer.TrustQuarantinedUntrusted)
		driftStatus = string(sanitizer.TrustQuarantinedUntrusted)
	}

	return model.VectorChunk{
		ChunkID:       fmt.Sprintf("extra:%s:%s:%s", sourceKind, shortSHA256Hex(absPath), filepath.Base(absPath)),
		SourceKind:    sourceKind,
		Language:      "markdown",
		Title:         title,
		BodyText:      bodyText,
		Verified:      false,
		CreatedAt:     modUnix,
		ContextPrefix: fmt.Sprintf("[%s | %s]", relPath, sourceKind),
		SourcePath:    relPath,
		ValidFrom:     modUnix,
		RecordedAt:    modUnix,
		AuthorType:    authorType,
		RationaleSlot: extraDocRationaleSlot(sourceKind),
		DriftStatus:   driftStatus,
	}, nil
}

func extractExtraDocTitle(body, fallbackFile string) string {
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if title := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); title != "" {
				return title
			}
		}
	}
	return strings.TrimSuffix(fallbackFile, filepath.Ext(fallbackFile))
}

func classifyExtraDocKind(relPath string) string {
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

func extraDocRationaleSlot(sourceKind string) string {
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

func shortSHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
