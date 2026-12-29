package vector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/pkg/bm25"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

const (
	defaultMaxChunkBytes      = 16384
	defaultMaxNeighborLabels  = 5
	defaultMaxDocSummaryBytes = 256
)

// CodeChunkIDPrefix starts the ID of a chunk built from a code symbol; the
// symbol ID follows it.
const CodeChunkIDPrefix = "code:"

// ChunkerOption configures a DefaultGraphChunker.
type ChunkerOption func(*DefaultGraphChunker)

// WithMaxChunkBytes sets the maximum UTF-8 byte length of emitted chunk bodies.
func WithMaxChunkBytes(maxBytes int) ChunkerOption {
	return func(c *DefaultGraphChunker) {
		if maxBytes > 0 {
			c.maxChunkBytes = maxBytes
		}
	}
}

// DefaultGraphChunker implements spi.Chunker, transforming symbol metadata and
// 1-hop neighborhood context into deterministic, graph-enriched VectorChunks:
//
//	[path | lang | kind | qname | signature | callers | callees | doc_summary]\n<body>
type DefaultGraphChunker struct {
	maxChunkBytes int
}

var _ spi.Chunker = (*DefaultGraphChunker)(nil)

// NewDefaultGraphChunker constructs a DefaultGraphChunker with optional settings.
func NewDefaultGraphChunker(opts ...ChunkerOption) *DefaultGraphChunker {
	c := &DefaultGraphChunker{
		maxChunkBytes: defaultMaxChunkBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// ChunkSymbol builds a contextual graph-enriched VectorChunk for in.Symbol.
func (c *DefaultGraphChunker) ChunkSymbol(ctx context.Context, in spi.ChunkInput) ([]model.VectorChunk, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	sym := in.Symbol
	if sym.SymbolID == "" || sym.Layer == model.LayerOutside {
		return nil, nil
	}
	if sym.Kind == "file" || sym.Kind == "module" {
		return nil, nil
	}

	filePath := filepath.ToSlash(strings.TrimSpace(in.FilePath))
	if filePath == "" {
		filePath = filepath.ToSlash(strings.TrimSpace(sym.FilePath))
	}
	lang := strings.TrimSpace(sym.Language)
	kind := strings.TrimSpace(sym.Kind)
	qname := strings.TrimSpace(sym.QualifiedName)
	if qname == "" {
		qname = strings.TrimSpace(sym.Name)
	}
	if qname == "" {
		qname = sym.SymbolID
	}
	sig := strings.TrimSpace(sym.Signature)

	body := strings.TrimSpace(in.SourceBody)
	if body == "" {
		body = sig
	}
	if body == "" {
		return nil, nil
	}

	callersStr := formatPeerList(in.Callers, defaultMaxNeighborLabels)
	calleesStr := formatPeerList(in.Callees, defaultMaxNeighborLabels)
	docSummary := compactDocSummary(sym.DocSummary, defaultMaxDocSummaryBytes)
	var prefix string
	if docSummary != "" {
		prefix = fmt.Sprintf("[%s | %s | %s | %s | %s | callers:%s | callees:%s | doc_summary:%s]",
			filePath, lang, kind, qname, sig, callersStr, calleesStr, docSummary)
	} else {
		prefix = fmt.Sprintf("[%s | %s | %s | %s | %s | callers:%s | callees:%s]",
			filePath, lang, kind, qname, sig, callersStr, calleesStr)
	}

	fullText := prefix + "\n" + body
	if len(fullText) > c.maxChunkBytes {
		fullText = truncateUTF8Bytes(fullText, c.maxChunkBytes)
	}

	codeHash := sha256HexString(body)
	tokens := dedupStrings(bm25.Tokenize(strings.Join([]string{
		qname, sig, callersStr, calleesStr, docSummary, filePath, body,
	}, " ")))

	chunk := model.VectorChunk{
		ChunkID:        CodeChunkIDPrefix + sym.SymbolID,
		SourceKind:     "code",
		Language:       lang,
		Title:          qname,
		BodyText:       fullText,
		Verified:       false,
		ContextPrefix:  prefix,
		SearchTokens:   strings.Join(tokens, " "),
		SourcePath:     filePath,
		AuthorType:     string(sanitizer.TrustDeterministicUnreviewed),
		RationaleSlot:  "summary",
		LinkedCodeHash: codeHash,
		DriftStatus:    "fresh",
	}
	return []model.VectorChunk{chunk}, nil
}

func formatPeerList(peers []string, maxPeers int) string {
	cleaned := dedupStrings(peers)
	if len(cleaned) == 0 {
		return "none"
	}
	if maxPeers > 0 && len(cleaned) > maxPeers {
		cleaned = cleaned[:maxPeers]
	}
	return strings.Join(cleaned, ",")
}

func compactDocSummary(raw string, maxBytes int) string {
	trimmed := strings.Join(strings.Fields(raw), " ")
	if trimmed == "" {
		return ""
	}
	if maxBytes > 0 && len(trimmed) > maxBytes {
		return truncateUTF8Bytes(trimmed, maxBytes)
	}
	return trimmed
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
