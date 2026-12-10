// Package treesittercgo provides an optional CGO Tree-sitter CSTBackend
// adapter implementing internal/frontends/treesitter.CSTBackend.
//
// It lives in an isolated Go submodule (adapters/treesitter-cgo) so the root
// module builds 100% Pure Go with CGO_ENABLED=0 and zero Tree-sitter C
// dependencies unless explicitly opted into.
package treesittercgo

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/0xmhha/knowledge-system/internal/frontends/treesitter"
	sitter "github.com/tree-sitter/go-tree-sitter"
	jsbind "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	tsbind "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
)

type cgoBackend struct {
	langs map[string]*sitter.Language
}

// NewBackend constructs a CGO Tree-sitter CSTBackend supporting "ts", "tsx",
// "js", and "jsx".
func NewBackend() treesitter.CSTBackend {
	return &cgoBackend{
		langs: map[string]*sitter.Language{
			"ts":  sitter.NewLanguage(unsafe.Pointer(tsbind.LanguageTypescript())),
			"tsx": sitter.NewLanguage(unsafe.Pointer(tsbind.LanguageTSX())),
			"js":  sitter.NewLanguage(unsafe.Pointer(jsbind.Language())),
			"jsx": sitter.NewLanguage(unsafe.Pointer(jsbind.Language())),
		},
	}
}

func normalizeGrammar(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "ts", "typescript":
		return "ts"
	case "tsx":
		return "tsx"
	case "js", "javascript", "mjs", "cjs":
		return "js"
	case "jsx":
		return "jsx"
	default:
		return strings.ToLower(strings.TrimSpace(lang))
	}
}

func (b *cgoBackend) Supports(lang string) bool {
	if b == nil {
		return false
	}
	_, ok := b.langs[normalizeGrammar(lang)]
	return ok
}

func (b *cgoBackend) NewParser(lang string) (treesitter.CSTParser, error) {
	if b == nil {
		return nil, treesitter.ErrUnsupportedGrammar
	}
	norm := normalizeGrammar(lang)
	tsLang, ok := b.langs[norm]
	if !ok {
		return nil, fmt.Errorf("%w: %q", treesitter.ErrUnsupportedGrammar, lang)
	}
	p := sitter.NewParser()
	if err := p.SetLanguage(tsLang); err != nil {
		p.Close()
		return nil, fmt.Errorf("treesitter-cgo: set language (%s): %w", norm, err)
	}
	return &cgoParser{parser: p}, nil
}

type cgoParser struct {
	parser *sitter.Parser
}

func (p *cgoParser) Parse(ctx context.Context, src []byte) (*treesitter.Tree, error) {
	if p == nil || p.parser == nil {
		return nil, treesitter.ErrPoolClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, context.DeadlineExceeded
		}
		micros := uint64(rem.Microseconds())
		if micros == 0 {
			micros = 1
		}
		p.parser.SetTimeoutMicros(micros) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	} else {
		p.parser.SetTimeoutMicros(0) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	}

	var cancelFlag uintptr
	p.parser.SetCancellationFlag(&cancelFlag) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	finish := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			atomic.StoreUintptr(&cancelFlag, 1)
		case <-finish:
		}
	}()

	sTree := p.parser.Parse(src, nil)
	close(finish)
	<-watcherDone
	p.parser.SetCancellationFlag(nil) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26

	if sTree == nil {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %v", treesitter.ErrParseTimedOut, err)
		}
		return nil, treesitter.ErrParseTimedOut
	}
	defer sTree.Close()

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", treesitter.ErrParseTimedOut, err)
	}

	sRoot := sTree.RootNode()
	if sRoot == nil {
		return nil, treesitter.ErrParseTimedOut
	}
	cursor := sRoot.Walk()
	defer cursor.Close()

	root := convertCursorNode(cursor)
	return treesitter.NewTree(root, nil), nil
}

func (p *cgoParser) Reset() {
	if p != nil && p.parser != nil {
		p.parser.Reset()
		p.parser.SetTimeoutMicros(0) //nolint:staticcheck // go-tree-sitter v0.25 uses SetTimeoutMicros/SetCancellationFlag until v0.26
	}
}

func (p *cgoParser) Close() {
	if p != nil && p.parser != nil {
		p.parser.Close()
		p.parser = nil
	}
}

func convertCursorNode(c *sitter.TreeCursor) *treesitter.Node {
	sn := c.Node()
	if sn == nil {
		return nil
	}
	sp := sn.StartPosition()
	ep := sn.EndPosition()
	out := treesitter.NewNode(
		sn.Kind(),
		sn.IsNamed(),
		sn.HasError(),
		sn.StartByte(),
		sn.EndByte(),
		treesitter.Point{Row: sp.Row, Column: sp.Column},
		treesitter.Point{Row: ep.Row, Column: ep.Column},
	)
	if c.GotoFirstChild() {
		for {
			fieldName := c.FieldName()
			child := convertCursorNode(c)
			if child != nil {
				out.AddChild(child, fieldName)
			}
			if !c.GotoNextSibling() {
				break
			}
		}
		c.GotoParent()
	}
	return out
}
