// Package identity implements Canonical SymbolID Grammar v2 and deterministic
// 63-bit surrogate key derivation for symbols and files across all supported
// languages.
package identity

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// Supported language prefixes in Canonical SymbolID Grammar v2.
const (
	LangGo     = "go"
	LangPython = "py"
	LangTS     = "ts"
	LangJS     = "js"
	LangRust   = "rs"
	LangC      = "c"
	LangCPP    = "cpp"
	LangJava   = "java"
	LangSol    = "sol"
	LangProto  = "proto"
)

var (
	ErrInvalidSymbolID = errors.New("identity: invalid symbol_id")
	ErrUnsupportedLang = errors.New("identity: unsupported language")
)

// Parts represents the parsed components of a Canonical SymbolID v2:
//
//	symbol_id = lang ":" module_id ":" symbol_path [ "#" overload_sig ] [ "@" local_disamb ]
type Parts struct {
	Lang        string
	ModuleID    string
	SymbolPath  string
	OverloadSig string
	LocalDisamb string
}

// IsSupportedLang reports whether lang is one of the canonical grammar v2 languages.
func IsSupportedLang(lang string) bool {
	switch lang {
	case LangGo, LangPython, LangTS, LangJS, LangRust, LangC, LangCPP, LangJava, LangSol, LangProto:
		return true
	default:
		return false
	}
}

// Format encodes Parts into a canonical SymbolID v2 string.
func Format(p Parts) string {
	var b strings.Builder
	b.Grow(len(p.Lang) + len(p.ModuleID) + len(p.SymbolPath) + len(p.OverloadSig) + len(p.LocalDisamb) + 4)
	b.WriteString(p.Lang)
	b.WriteByte(':')
	b.WriteString(p.ModuleID)
	b.WriteByte(':')
	b.WriteString(p.SymbolPath)
	if p.OverloadSig != "" {
		b.WriteByte('#')
		b.WriteString(p.OverloadSig)
	}
	if p.LocalDisamb != "" {
		b.WriteByte('@')
		b.WriteString(p.LocalDisamb)
	}
	return b.String()
}

// Parse decodes a canonical SymbolID v2 string into its Parts.
func Parse(id string) (Parts, error) {
	if id == "" {
		return Parts{}, fmt.Errorf("%w: empty", ErrInvalidSymbolID)
	}
	langIdx := strings.IndexByte(id, ':')
	if langIdx <= 0 {
		return Parts{}, fmt.Errorf("%w: missing language prefix in %q", ErrInvalidSymbolID, id)
	}
	lang := id[:langIdx]
	if !IsSupportedLang(lang) {
		return Parts{}, fmt.Errorf("%w: %q", ErrUnsupportedLang, lang)
	}

	rest := id[langIdx+1:]
	if rest == "" {
		return Parts{}, fmt.Errorf("%w: missing module_id and symbol_path in %q", ErrInvalidSymbolID, id)
	}

	// Find the single ':' separating module_id from symbol_path.
	// Double colons '::' (Rust/C++) and a leading 'tu:' prefix (C/C++
	// translation-unit scope) are part of module_id, not the delimiter.
	scanStart := 0
	if strings.HasPrefix(rest, "tu:") {
		scanStart = 3
	}
	modSep := findSingleColon(rest, scanStart)
	if modSep <= 0 || modSep+1 >= len(rest) {
		return Parts{}, fmt.Errorf("%w: missing module_id/symbol_path delimiter in %q", ErrInvalidSymbolID, id)
	}
	moduleID := rest[:modSep]
	tail := rest[modSep+1:]

	var localDisamb string
	if atIdx := lastIndexOutsideBrackets(tail, '@'); atIdx >= 0 {
		localDisamb = tail[atIdx+1:]
		if localDisamb == "" {
			return Parts{}, fmt.Errorf("%w: empty local_disamb in %q", ErrInvalidSymbolID, id)
		}
		tail = tail[:atIdx]
	}

	var overloadSig string
	symbolPath := tail
	if hashIdx := indexOutsideBrackets(tail, '#'); hashIdx >= 0 {
		overloadSig = tail[hashIdx+1:]
		if overloadSig == "" {
			return Parts{}, fmt.Errorf("%w: empty overload_sig in %q", ErrInvalidSymbolID, id)
		}
		symbolPath = tail[:hashIdx]
	}

	if symbolPath == "" {
		return Parts{}, fmt.Errorf("%w: empty symbol_path in %q", ErrInvalidSymbolID, id)
	}

	return Parts{
		Lang:        lang,
		ModuleID:    moduleID,
		SymbolPath:  symbolPath,
		OverloadSig: overloadSig,
		LocalDisamb: localDisamb,
	}, nil
}

// SimpleName extracts the terminal member name from a symbol_path across all
// supported language syntaxes (Go receiver methods, Rust trait impls, C++
// namespaces, Python/TS/Java dotted members), stripping any trailing overload
// signature or local disambiguator.
func SimpleName(symbolPath string) string {
	if symbolPath == "" {
		return ""
	}
	// Strip optional @local_disamb and #overload_sig if passed directly.
	if atIdx := lastIndexOutsideBrackets(symbolPath, '@'); atIdx >= 0 {
		symbolPath = symbolPath[:atIdx]
	}
	if hashIdx := indexOutsideBrackets(symbolPath, '#'); hashIdx >= 0 {
		symbolPath = symbolPath[:hashIdx]
	}

	lastSepEnd := 0
	depth := 0
	for i := 0; i < len(symbolPath); i++ {
		switch symbolPath[i] {
		case '(', '[', '<':
			depth++
		case ')', ']', '>':
			if depth > 0 {
				depth--
			}
		case '.':
			if depth == 0 {
				lastSepEnd = i + 1
			}
		case ':':
			if depth == 0 && i+1 < len(symbolPath) && symbolPath[i+1] == ':' {
				lastSepEnd = i + 2
				i++ // skip second ':'
			}
		}
	}
	if lastSepEnd >= len(symbolPath) {
		return symbolPath
	}
	return symbolPath[lastSepEnd:]
}

// SymPK returns a deterministic non-zero signed 63-bit integer surrogate key
// derived from SHA-256 of symbolID. Guaranteed to be in [1, math.MaxInt64].
func SymPK(symbolID string) int64 {
	sum := sha256.Sum256([]byte(symbolID))
	return truncate63NonZero(sum[:8])
}

// SymPKForGen returns a deterministic non-zero signed 63-bit integer surrogate
// key scoped to (viewGen, symbolID). Shadow generations use SymPKForGen so
// new symbol rows never collide with or trigger ON DELETE CASCADE against
// active view_gen rows before atomic swap. When viewGen == 0, it delegates
// directly to SymPK(symbolID).
func SymPKForGen(viewGen int64, symbolID string) int64 {
	if viewGen == 0 {
		return SymPK(symbolID)
	}
	var buf [9]byte
	binary.BigEndian.PutUint64(buf[:8], uint64(viewGen))
	buf[8] = 0
	h := sha256.New()
	h.Write(buf[:])
	h.Write([]byte(symbolID))
	sum := h.Sum(nil)
	return truncate63NonZero(sum[:8])
}

// FileID returns a deterministic non-zero signed 63-bit integer surrogate key
// for (viewGen, filePath).
func FileID(viewGen int64, filePath string) int64 {
	var buf [9]byte
	binary.BigEndian.PutUint64(buf[:8], uint64(viewGen))
	buf[8] = 0
	h := sha256.New()
	h.Write(buf[:])
	h.Write([]byte(filePath))
	sum := h.Sum(nil)
	return truncate63NonZero(sum[:8])
}

func truncate63NonZero(b []byte) int64 {
	v := int64(binary.BigEndian.Uint64(b) & 0x7FFFFFFFFFFFFFFF)
	if v == 0 {
		return 1
	}
	return v
}

func findSingleColon(s string, start int) int {
	for i := start; i < len(s); i++ {
		if s[i] != ':' {
			continue
		}
		prevColon := i > 0 && s[i-1] == ':'
		nextColon := i+1 < len(s) && s[i+1] == ':'
		if !prevColon && !nextColon {
			return i
		}
	}
	return -1
}

func indexOutsideBrackets(s string, target byte) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == target && depth == 0 {
			return i
		}
		switch c {
		case '(', '[', '<':
			depth++
		case ')', ']', '>':
			if depth > 0 {
				depth--
			}
		}
	}
	return -1
}

func lastIndexOutsideBrackets(s string, target byte) int {
	depth := 0
	last := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == target && depth == 0 {
			last = i
		}
		switch c {
		case '(', '[', '<':
			depth++
		case ')', ']', '>':
			if depth > 0 {
				depth--
			}
		}
	}
	return last
}
