// Package wire re-exports the CKX1 compact tab-delimited wire encoder and
// decoder from github.com/0xmhha/knowledge-system/pkg/wire for backward
// compatibility with internal callers.
package wire

import pkgwire "github.com/0xmhha/knowledge-system/pkg/wire"

// Type aliases for CKX1 wire structures.
type (
	Header      = pkgwire.Header
	Section     = pkgwire.Section
	BodyLine    = pkgwire.BodyLine
	BodyBlock   = pkgwire.BodyBlock
	Document    = pkgwire.Document
	CoreSymbol  = pkgwire.CoreSymbol
	Relation    = pkgwire.Relation
	Alert       = pkgwire.Alert
	Constraint  = pkgwire.Constraint
	RelatedTest = pkgwire.RelatedTest
	Card        = pkgwire.Card
)

// AnchorBody constructs a BodyBlock from raw source text starting at startLine.
func AnchorBody(file string, startLine int, src string) BodyBlock {
	return pkgwire.AnchorBody(file, startLine, src)
}

// BuildCardDocument converts a Card into a CKX1 Document.
func BuildCardDocument(card Card) Document {
	return pkgwire.BuildCardDocument(card)
}

// FormatCard encodes a Single-Turn Senior Engineer Card directly to CKX1 wire text.
func FormatCard(card Card) string {
	return pkgwire.FormatCard(card)
}

// Encode serializes a CKX1 Document to its compact, lossless wire representation.
func Encode(doc Document) string {
	return pkgwire.Encode(doc)
}

// Decode parses a CKX1 wire payload back into a Document.
func Decode(raw string) (Document, error) {
	return pkgwire.Decode(raw)
}
