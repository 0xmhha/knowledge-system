// Package scipbridge implements a pure-Go SCIP (Source Code Intelligence
// Protocol) Protobuf binary wire decoder/encoder and SPI SemanticUnit importer
// supporting TypeScript, JavaScript, Python, Rust, Java, C, and C++.
package scipbridge

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// SCIP SymbolRole bitmask constants (from scip.proto).
const (
	RoleUnspecified int32 = 0
	RoleDefinition  int32 = 1 << 0 // 1
	RoleImport      int32 = 1 << 1 // 2
	RoleWriteAccess int32 = 1 << 2 // 4
	RoleReadAccess  int32 = 1 << 3 // 8
	RoleGenerated   int32 = 1 << 4 // 16
	RoleTest        int32 = 1 << 5 // 32
)

// SCIP SymbolInformation.Kind constants (subset matching scip.proto).
const (
	SymbolKindUnspecified  int32 = 0
	SymbolKindClass        int32 = 7
	SymbolKindConstant     int32 = 8
	SymbolKindConstructor  int32 = 9
	SymbolKindEnum         int32 = 11
	SymbolKindEnumMember   int32 = 12
	SymbolKindField        int32 = 15
	SymbolKindFunction     int32 = 17
	SymbolKindInterface    int32 = 21
	SymbolKindMacro        int32 = 25
	SymbolKindMethod       int32 = 26
	SymbolKindModule       int32 = 29
	SymbolKindNamespace    int32 = 30
	SymbolKindPackage      int32 = 35
	SymbolKindProperty     int32 = 41
	SymbolKindStruct       int32 = 49
	SymbolKindTrait        int32 = 53
	SymbolKindType         int32 = 54
	SymbolKindTypeAlias    int32 = 55
	SymbolKindVariable     int32 = 61
)

// Index represents a decoded SCIP Index message.
type Index struct {
	Metadata        Metadata
	Documents       []Document
	ExternalSymbols []SymbolInformation
}

// Metadata represents SCIP Index.Metadata.
type Metadata struct {
	Version              int32
	ToolInfo             ToolInfo
	ProjectRoot          string
	TextDocumentEncoding int32
}

// ToolInfo represents SCIP Metadata.ToolInfo.
type ToolInfo struct {
	Name      string
	Version   string
	Arguments []string
}

// Document represents a SCIP Document.
type Document struct {
	Language     string
	RelativePath string
	Occurrences  []Occurrence
	Symbols      []SymbolInformation
	Text         string
}

// Occurrence represents a SCIP Occurrence inside a Document.
type Occurrence struct {
	Range          []int32
	Symbol         string
	SymbolRoles    int32
	EnclosingRange []int32
}

// SymbolInformation represents SCIP SymbolInformation.
type SymbolInformation struct {
	Symbol                 string
	Documentation          []string
	Relationships          []Relationship
	Kind                   int32
	DisplayName            string
	SignatureDocumentation *Document
	EnclosingSymbol        string
}

// Relationship represents SCIP Relationship.
type Relationship struct {
	Symbol           string
	IsReference      bool
	IsImplementation bool
	IsTypeDefinition bool
	IsDefinition     bool
}

var (
	errTruncatedVarint = errors.New("scipbridge: truncated varint")
	errInvalidWireType = errors.New("scipbridge: invalid protobuf wire type")
	errTruncatedBytes  = errors.New("scipbridge: truncated length-delimited field")
)

const (
	wireVarint = 0
	wireFixed64 = 1
	wireBytes  = 2
	wireFixed32 = 5
)

// EncodeIndex serializes idx into canonical SCIP Protobuf binary wire format.
func EncodeIndex(idx Index) []byte {
	var b []byte
	if hasMetadata(idx.Metadata) {
		b = appendBytesField(b, 1, encodeMetadata(idx.Metadata))
	}
	for _, doc := range idx.Documents {
		b = appendBytesField(b, 2, encodeDocument(doc))
	}
	for _, ext := range idx.ExternalSymbols {
		b = appendBytesField(b, 3, encodeSymbolInfo(ext))
	}
	return b
}

// DecodeIndex decodes a SCIP Protobuf binary payload into Index.
func DecodeIndex(data []byte) (Index, error) {
	var idx Index
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return idx, fmt.Errorf("decode Index tag: %w", err)
		}
		pos += n

		switch fieldNum {
		case 1:
			if wt != wireBytes {
				return idx, fmt.Errorf("Index.metadata expected bytes wire type, got %d", wt)
			}
			val, m, err := consumeBytes(data[pos:])
			if err != nil {
				return idx, fmt.Errorf("decode Index.metadata: %w", err)
			}
			pos += m
			meta, err := decodeMetadata(val)
			if err != nil {
				return idx, err
			}
			idx.Metadata = meta
		case 2:
			if wt != wireBytes {
				return idx, fmt.Errorf("Index.documents expected bytes wire type, got %d", wt)
			}
			val, m, err := consumeBytes(data[pos:])
			if err != nil {
				return idx, fmt.Errorf("decode Index.documents: %w", err)
			}
			pos += m
			doc, err := decodeDocument(val)
			if err != nil {
				return idx, err
			}
			idx.Documents = append(idx.Documents, doc)
		case 3:
			if wt != wireBytes {
				return idx, fmt.Errorf("Index.external_symbols expected bytes wire type, got %d", wt)
			}
			val, m, err := consumeBytes(data[pos:])
			if err != nil {
				return idx, fmt.Errorf("decode Index.external_symbols: %w", err)
			}
			pos += m
			sym, err := decodeSymbolInfo(val)
			if err != nil {
				return idx, err
			}
			idx.ExternalSymbols = append(idx.ExternalSymbols, sym)
		default:
			m, err := skipField(data[pos:], wt)
			if err != nil {
				return idx, err
			}
			pos += m
		}
	}
	return idx, nil
}

func hasMetadata(m Metadata) bool {
	return m.Version != 0 || m.ProjectRoot != "" || m.TextDocumentEncoding != 0 ||
		m.ToolInfo.Name != "" || m.ToolInfo.Version != "" || len(m.ToolInfo.Arguments) > 0
}

func encodeMetadata(m Metadata) []byte {
	var b []byte
	if m.Version != 0 {
		b = appendVarintField(b, 1, uint64(uint32(m.Version)))
	}
	if m.ToolInfo.Name != "" || m.ToolInfo.Version != "" || len(m.ToolInfo.Arguments) > 0 {
		b = appendBytesField(b, 2, encodeToolInfo(m.ToolInfo))
	}
	if m.ProjectRoot != "" {
		b = appendStringField(b, 3, m.ProjectRoot)
	}
	if m.TextDocumentEncoding != 0 {
		b = appendVarintField(b, 4, uint64(uint32(m.TextDocumentEncoding)))
	}
	return b
}

func encodeToolInfo(ti ToolInfo) []byte {
	var b []byte
	if ti.Name != "" {
		b = appendStringField(b, 1, ti.Name)
	}
	if ti.Version != "" {
		b = appendStringField(b, 2, ti.Version)
	}
	for _, arg := range ti.Arguments {
		b = appendStringField(b, 3, arg)
	}
	return b
}

func encodeDocument(d Document) []byte {
	var b []byte
	if d.RelativePath != "" {
		b = appendStringField(b, 1, d.RelativePath)
	}
	for _, occ := range d.Occurrences {
		b = appendBytesField(b, 2, encodeOccurrence(occ))
	}
	for _, sym := range d.Symbols {
		b = appendBytesField(b, 3, encodeSymbolInfo(sym))
	}
	if d.Language != "" {
		b = appendStringField(b, 4, d.Language)
	}
	if d.Text != "" {
		b = appendStringField(b, 6, d.Text)
	}
	return b
}

func encodeOccurrence(o Occurrence) []byte {
	var b []byte
	if len(o.Range) > 0 {
		b = appendPackedInt32Field(b, 1, o.Range)
	}
	if o.Symbol != "" {
		b = appendStringField(b, 2, o.Symbol)
	}
	if o.SymbolRoles != 0 {
		b = appendVarintField(b, 3, uint64(uint32(o.SymbolRoles)))
	}
	if len(o.EnclosingRange) > 0 {
		b = appendPackedInt32Field(b, 7, o.EnclosingRange)
	}
	return b
}

func encodeSymbolInfo(s SymbolInformation) []byte {
	var b []byte
	if s.Symbol != "" {
		b = appendStringField(b, 1, s.Symbol)
	}
	for _, doc := range s.Documentation {
		b = appendStringField(b, 3, doc)
	}
	for _, rel := range s.Relationships {
		b = appendBytesField(b, 4, encodeRelationship(rel))
	}
	if s.Kind != 0 {
		b = appendVarintField(b, 5, uint64(uint32(s.Kind)))
	}
	if s.DisplayName != "" {
		b = appendStringField(b, 6, s.DisplayName)
	}
	if s.SignatureDocumentation != nil {
		b = appendBytesField(b, 7, encodeDocument(*s.SignatureDocumentation))
	}
	if s.EnclosingSymbol != "" {
		b = appendStringField(b, 8, s.EnclosingSymbol)
	}
	return b
}

func encodeRelationship(r Relationship) []byte {
	var b []byte
	if r.Symbol != "" {
		b = appendStringField(b, 1, r.Symbol)
	}
	if r.IsReference {
		b = appendVarintField(b, 2, 1)
	}
	if r.IsImplementation {
		b = appendVarintField(b, 3, 1)
	}
	if r.IsTypeDefinition {
		b = appendVarintField(b, 4, 1)
	}
	if r.IsDefinition {
		b = appendVarintField(b, 5, 1)
	}
	return b
}

func decodeMetadata(data []byte) (Metadata, error) {
	var m Metadata
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return m, err
		}
		pos += n
		switch fieldNum {
		case 1:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return m, err
			}
			pos += k
			m.Version = int32(uint32(v))
		case 2:
			if wt != wireBytes {
				return m, errInvalidWireType
			}
			val, k, err := consumeBytes(data[pos:])
			if err != nil {
				return m, err
			}
			pos += k
			ti, err := decodeToolInfo(val)
			if err != nil {
				return m, err
			}
			m.ToolInfo = ti
		case 3:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return m, err
			}
			pos += k
			m.ProjectRoot = s
		case 4:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return m, err
			}
			pos += k
			m.TextDocumentEncoding = int32(uint32(v))
		default:
			k, err := skipField(data[pos:], wt)
			if err != nil {
				return m, err
			}
			pos += k
		}
	}
	return m, nil
}

func decodeToolInfo(data []byte) (ToolInfo, error) {
	var ti ToolInfo
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return ti, err
		}
		pos += n
		switch fieldNum {
		case 1:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return ti, err
			}
			pos += k
			ti.Name = s
		case 2:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return ti, err
			}
			pos += k
			ti.Version = s
		case 3:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return ti, err
			}
			pos += k
			ti.Arguments = append(ti.Arguments, s)
		default:
			k, err := skipField(data[pos:], wt)
			if err != nil {
				return ti, err
			}
			pos += k
		}
	}
	return ti, nil
}

func decodeDocument(data []byte) (Document, error) {
	var d Document
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return d, err
		}
		pos += n
		switch fieldNum {
		case 1:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return d, err
			}
			pos += k
			d.RelativePath = s
		case 2:
			if wt != wireBytes {
				return d, errInvalidWireType
			}
			val, k, err := consumeBytes(data[pos:])
			if err != nil {
				return d, err
			}
			pos += k
			occ, err := decodeOccurrence(val)
			if err != nil {
				return d, err
			}
			d.Occurrences = append(d.Occurrences, occ)
		case 3:
			if wt != wireBytes {
				return d, errInvalidWireType
			}
			val, k, err := consumeBytes(data[pos:])
			if err != nil {
				return d, err
			}
			pos += k
			sym, err := decodeSymbolInfo(val)
			if err != nil {
				return d, err
			}
			d.Symbols = append(d.Symbols, sym)
		case 4:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return d, err
			}
			pos += k
			d.Language = s
		case 6:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return d, err
			}
			pos += k
			d.Text = s
		default:
			k, err := skipField(data[pos:], wt)
			if err != nil {
				return d, err
			}
			pos += k
		}
	}
	return d, nil
}

func decodeOccurrence(data []byte) (Occurrence, error) {
	var o Occurrence
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return o, err
		}
		pos += n
		switch fieldNum {
		case 1:
			vals, k, err := consumeInt32List(data[pos:], wt)
			if err != nil {
				return o, err
			}
			pos += k
			o.Range = append(o.Range, vals...)
		case 2:
			s, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return o, err
			}
			pos += k
			o.Symbol = s
		case 3:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return o, err
			}
			pos += k
			o.SymbolRoles = int32(uint32(v))
		case 7:
			vals, k, err := consumeInt32List(data[pos:], wt)
			if err != nil {
				return o, err
			}
			pos += k
			o.EnclosingRange = append(o.EnclosingRange, vals...)
		default:
			k, err := skipField(data[pos:], wt)
			if err != nil {
				return o, err
			}
			pos += k
		}
	}
	return o, nil
}

func decodeSymbolInfo(data []byte) (SymbolInformation, error) {
	var s SymbolInformation
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return s, err
		}
		pos += n
		switch fieldNum {
		case 1:
			str, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return s, err
			}
			pos += k
			s.Symbol = str
		case 3:
			str, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return s, err
			}
			pos += k
			s.Documentation = append(s.Documentation, str)
		case 4:
			if wt != wireBytes {
				return s, errInvalidWireType
			}
			val, k, err := consumeBytes(data[pos:])
			if err != nil {
				return s, err
			}
			pos += k
			rel, err := decodeRelationship(val)
			if err != nil {
				return s, err
			}
			s.Relationships = append(s.Relationships, rel)
		case 5:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return s, err
			}
			pos += k
			s.Kind = int32(uint32(v))
		case 6:
			str, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return s, err
			}
			pos += k
			s.DisplayName = str
		case 7:
			if wt != wireBytes {
				return s, errInvalidWireType
			}
			val, k, err := consumeBytes(data[pos:])
			if err != nil {
				return s, err
			}
			pos += k
			doc, err := decodeDocument(val)
			if err != nil {
				return s, err
			}
			s.SignatureDocumentation = &doc
		case 8:
			str, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return s, err
			}
			pos += k
			s.EnclosingSymbol = str
		default:
			k, err := skipField(data[pos:], wt)
			if err != nil {
				return s, err
			}
			pos += k
		}
	}
	return s, nil
}

func decodeRelationship(data []byte) (Relationship, error) {
	var r Relationship
	pos := 0
	for pos < len(data) {
		fieldNum, wt, n, err := consumeTag(data[pos:])
		if err != nil {
			return r, err
		}
		pos += n
		switch fieldNum {
		case 1:
			str, k, err := consumeStringChecked(data[pos:], wt)
			if err != nil {
				return r, err
			}
			pos += k
			r.Symbol = str
		case 2:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return r, err
			}
			pos += k
			r.IsReference = v != 0
		case 3:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return r, err
			}
			pos += k
			r.IsImplementation = v != 0
		case 4:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return r, err
			}
			pos += k
			r.IsTypeDefinition = v != 0
		case 5:
			v, k, err := consumeVarintChecked(data[pos:], wt)
			if err != nil {
				return r, err
			}
			pos += k
			r.IsDefinition = v != 0
		default:
			k, err := skipField(data[pos:], wt)
			if err != nil {
				return r, err
			}
			pos += k
		}
	}
	return r, nil
}

// --- Low-level Protobuf wire primitives ---

func appendTag(b []byte, fieldNum int, wt int) []byte {
	return binary.AppendUvarint(b, uint64(fieldNum<<3|wt))
}

func appendVarintField(b []byte, fieldNum int, v uint64) []byte {
	b = appendTag(b, fieldNum, wireVarint)
	return binary.AppendUvarint(b, v)
}

func appendBytesField(b []byte, fieldNum int, payload []byte) []byte {
	b = appendTag(b, fieldNum, wireBytes)
	b = binary.AppendUvarint(b, uint64(len(payload)))
	return append(b, payload...)
}

func appendStringField(b []byte, fieldNum int, s string) []byte {
	b = appendTag(b, fieldNum, wireBytes)
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func appendPackedInt32Field(b []byte, fieldNum int, vals []int32) []byte {
	var packed []byte
	for _, v := range vals {
		packed = binary.AppendUvarint(packed, uint64(int64(v)))
	}
	return appendBytesField(b, fieldNum, packed)
}

func consumeTag(data []byte) (fieldNum int, wt int, n int, err error) {
	v, k := binary.Uvarint(data)
	if k <= 0 {
		return 0, 0, 0, errTruncatedVarint
	}
	return int(v >> 3), int(v & 0x7), k, nil
}

func consumeVarintChecked(data []byte, wt int) (uint64, int, error) {
	if wt != wireVarint {
		return 0, 0, errInvalidWireType
	}
	v, k := binary.Uvarint(data)
	if k <= 0 {
		return 0, 0, errTruncatedVarint
	}
	return v, k, nil
}

func consumeBytes(data []byte) ([]byte, int, error) {
	length, k := binary.Uvarint(data)
	if k <= 0 {
		return nil, 0, errTruncatedVarint
	}
	if length > uint64(len(data)-k) {
		return nil, 0, errTruncatedBytes
	}
	end := k + int(length)
	return data[k:end], end, nil
}

func consumeStringChecked(data []byte, wt int) (string, int, error) {
	if wt != wireBytes {
		return "", 0, errInvalidWireType
	}
	val, k, err := consumeBytes(data)
	if err != nil {
		return "", 0, err
	}
	return string(val), k, nil
}

func consumeInt32List(data []byte, wt int) ([]int32, int, error) {
	switch wt {
	case wireVarint:
		v, k := binary.Uvarint(data)
		if k <= 0 {
			return nil, 0, errTruncatedVarint
		}
		return []int32{int32(uint32(v))}, k, nil
	case wireBytes:
		packed, k, err := consumeBytes(data)
		if err != nil {
			return nil, 0, err
		}
		var out []int32
		pos := 0
		for pos < len(packed) {
			v, m := binary.Uvarint(packed[pos:])
			if m <= 0 {
				return nil, 0, errTruncatedVarint
			}
			out = append(out, int32(uint32(v)))
			pos += m
		}
		return out, k, nil
	default:
		return nil, 0, errInvalidWireType
	}
}

func skipField(data []byte, wt int) (int, error) {
	switch wt {
	case wireVarint:
		_, k := binary.Uvarint(data)
		if k <= 0 {
			return 0, errTruncatedVarint
		}
		return k, nil
	case wireFixed64:
		if len(data) < 8 {
			return 0, errTruncatedBytes
		}
		return 8, nil
	case wireBytes:
		_, k, err := consumeBytes(data)
		return k, err
	case wireFixed32:
		if len(data) < 4 {
			return 0, errTruncatedBytes
		}
		return 4, nil
	case 3:
		// Deprecated proto2 start-group; skip until matching end-group (wt=4).
		pos := 0
		for pos < len(data) {
			_, innerWT, n, err := consumeTag(data[pos:])
			if err != nil {
				return 0, err
			}
			pos += n
			if innerWT == 4 {
				return pos, nil
			}
			m, err := skipField(data[pos:], innerWT)
			if err != nil {
				return 0, err
			}
			pos += m
		}
		return 0, errTruncatedBytes
	case 4:
		return 0, nil
	default:
		return 0, fmt.Errorf("%w: %d", errInvalidWireType, wt)
	}
}

// unused guard for math import removal check
var _ = math.MaxInt32
