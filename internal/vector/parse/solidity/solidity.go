// Package solidity parses .sol via the vendored tree-sitter-solidity
// grammar (see internal/parse/solidity/binding). Emits symbol-level
// spans for the retrieval layer:
//
//   - contract/library/interface → KindContract / KindInterface
//   - function (inside contract)  → KindMethod ("Contract.fn")
//   - free function (rare, 0.7.4+) → KindFunction
//   - constructor                  → KindMethod ("Contract.constructor")
//   - modifier                     → KindModifier
//   - event                        → KindEvent
//   - struct                       → KindStruct
//   - enum                         → KindType
package solidity

import (
	"fmt"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"

	cparse "github.com/0xmhha/knowledge-system/internal/vector/parse"
	"github.com/0xmhha/knowledge-system/internal/vector/parse/solidity/binding"
	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

// Parser implements parse.Parser for .sol files.
type Parser struct{}

// New returns a stateless Solidity parser.
func New() *Parser { return &Parser{} }

func (p *Parser) Language() string { return "solidity" }

// Parse extracts contract-scoped + top-level declarations. Walks named
// children of the source_unit; recurses into contract/library/interface
// bodies so methods get qualified names.
func (p *Parser) Parse(file string, src []byte) ([]cparse.SymbolSpan, error) {
	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(binding.GetLanguage()); err != nil {
		return nil, fmt.Errorf("solidity: SetLanguage: %w", err)
	}
	tree := parser.Parse(src, nil)
	if tree == nil {
		return nil, fmt.Errorf("solidity: parser returned nil tree for %s", file)
	}
	defer tree.Close()

	var spans []cparse.SymbolSpan
	root := tree.RootNode()
	collectSpans(root, src, "", &spans)
	return spans, nil
}

// collectSpans descends named children. parentContract is non-empty
// inside a contract/library/interface body so methods get qualified
// (e.g. "Token.transfer").
func collectSpans(n *sitter.Node, src []byte, parentContract string, out *[]cparse.SymbolSpan) {
	for i := uint(0); i < n.NamedChildCount(); i++ {
		c := n.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Kind() {
		case "contract_declaration", "library_declaration":
			name := nameFromField(c, "name", src)
			if sp, ok := spanFor(c, src, name, types.KindContract); ok {
				*out = append(*out, sp)
			}
			collectSpans(c, src, name, out)

		case "interface_declaration":
			name := nameFromField(c, "name", src)
			if sp, ok := spanFor(c, src, name, types.KindInterface); ok {
				*out = append(*out, sp)
			}
			collectSpans(c, src, name, out)

		case "function_definition":
			name := nameFromField(c, "name", src)
			kind := types.KindFunction
			if parentContract != "" {
				kind = types.KindMethod
				name = parentContract + "." + name
			}
			if sp, ok := spanFor(c, src, name, kind); ok {
				*out = append(*out, sp)
			}

		case "constructor_definition":
			name := "constructor"
			if parentContract != "" {
				name = parentContract + ".constructor"
			}
			if sp, ok := spanFor(c, src, name, types.KindMethod); ok {
				*out = append(*out, sp)
			}

		case "modifier_definition":
			name := nameFromField(c, "name", src)
			if parentContract != "" && name != "" {
				name = parentContract + "." + name
			}
			if sp, ok := spanFor(c, src, name, types.KindModifier); ok {
				*out = append(*out, sp)
			}

		case "event_definition":
			name := nameFromField(c, "name", src)
			if parentContract != "" && name != "" {
				name = parentContract + "." + name
			}
			if sp, ok := spanFor(c, src, name, types.KindEvent); ok {
				*out = append(*out, sp)
			}

		case "struct_declaration":
			name := nameFromField(c, "name", src)
			if parentContract != "" && name != "" {
				name = parentContract + "." + name
			}
			if sp, ok := spanFor(c, src, name, types.KindStruct); ok {
				*out = append(*out, sp)
			}

		case "enum_declaration":
			name := nameFromField(c, "name", src)
			if parentContract != "" && name != "" {
				name = parentContract + "." + name
			}
			if sp, ok := spanFor(c, src, name, types.KindType); ok {
				*out = append(*out, sp)
			}

		default:
			// Recurse into other named children — pragma_directive,
			// import_directive, using_directive don't yield spans but
			// may wrap inner nodes we want.
			collectSpans(c, src, parentContract, out)
		}
	}
}

func spanFor(n *sitter.Node, src []byte, name string, kind types.SymbolKind) (cparse.SymbolSpan, bool) {
	if name == "" {
		return cparse.SymbolSpan{}, false
	}
	startB := n.StartByte()
	startLine := int(n.StartPosition().Row) + 1
	endB := n.EndByte()

	if commentB, commentRow, ok := leadingNatSpecStart(n, src); ok && commentB < startB {
		startB = commentB
		startLine = commentRow + 1
	}

	if int(endB) > len(src) || startB > endB {
		return cparse.SymbolSpan{}, false
	}
	return cparse.SymbolSpan{
		Name:      name,
		Kind:      kind,
		StartLine: startLine,
		EndLine:   int(n.EndPosition().Row) + 1,
		Text:      string(src[startB:endB]),
	}, true
}

// leadingNatSpecStart walks immediately preceding NatSpec comment siblings
// (/// ... lines or /** ... */ blocks) of n, extending the declaration span
// to include them.
func leadingNatSpecStart(target *sitter.Node, src []byte) (startByte uint, startRow int, ok bool) {
	nextRow := int(target.StartPosition().Row)
	maxGap := 1 // allow at most 1 blank line between NatSpec block and declaration
	cur := target.PrevSibling()
	for cur != nil {
		if cur.Kind() != "comment" {
			break
		}
		cb := cur.StartByte()
		ce := cur.EndByte()
		if int(ce) > len(src) || cb > ce {
			break
		}
		if !startsOnOwnLine(src, cb) {
			break
		}
		cStartRow := int(cur.StartPosition().Row)
		cEndRow := int(cur.EndPosition().Row)
		gap := nextRow - cEndRow - 1
		if gap > maxGap {
			break
		}
		text := string(src[cb:ce])
		if !isSolidityNatSpec(text) {
			break
		}
		startByte = cb
		startRow = cStartRow
		ok = true
		nextRow = cStartRow
		maxGap = 0
		cur = cur.PrevSibling()
	}
	return startByte, startRow, ok
}

func isSolidityNatSpec(text string) bool {
	return strings.HasPrefix(text, "///") || strings.HasPrefix(text, "/**")
}

func startsOnOwnLine(src []byte, pos uint) bool {
	i := int(pos)
	for i > 0 {
		b := src[i-1]
		if b == '\n' {
			return true
		}
		if b != ' ' && b != '\t' && b != '\r' {
			return false
		}
		i--
	}
	return true
}

func nameFromField(n *sitter.Node, fieldName string, src []byte) string {
	field := n.ChildByFieldName(fieldName)
	if field == nil {
		return ""
	}
	a := field.StartByte()
	b := field.EndByte()
	if int(b) > len(src) || a > b {
		return ""
	}
	return string(src[a:b])
}
