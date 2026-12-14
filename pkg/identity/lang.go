package identity

import (
	"path/filepath"
	"strings"
)

// Lang is the canonical language identifier shared across SymbolID grammar v2,
// build-scope resolution, LSP routing, and storage indexing.
type Lang string

// String implements fmt.Stringer.
func (l Lang) String() string {
	return string(l)
}

// IsValid reports whether l is a canonical supported language identifier.
func (l Lang) IsValid() bool {
	return IsSupportedLang(string(l))
}

// Typed canonical language constants for names not previously exported as
// untyped constants. Existing untyped constants (LangGo, LangPython, LangTS,
// LangJS, LangRust, LangC, LangCPP, LangJava, LangSol, LangProto) remain
// untyped for backward compatibility with existing string fields and convert
// implicitly to Lang when used in typed Lang contexts.
const (
	LangTypeScript Lang = LangTS
	LangJavaScript Lang = LangJS
	LangSolidity   Lang = LangSol
	LangProtobuf   Lang = LangProto
)

// LangSpec describes a canonical language entry in the identity registry.
type LangSpec struct {
	Canonical  Lang
	Aliases    []string
	Extensions []string
}

var langSpecs = []LangSpec{
	{
		Canonical:  LangGo,
		Aliases:    []string{"go", "golang"},
		Extensions: []string{".go"},
	},
	{
		Canonical:  LangPython,
		Aliases:    []string{"py", "python", "pyi", "py3", "python3"},
		Extensions: []string{".py", ".pyi"},
	},
	{
		Canonical:  LangTypeScript,
		Aliases:    []string{"ts", "typescript", "tsx", "mts", "cts"},
		Extensions: []string{".ts", ".tsx", ".mts", ".cts"},
	},
	{
		Canonical:  LangJavaScript,
		Aliases:    []string{"js", "javascript", "jsx", "mjs", "cjs"},
		Extensions: []string{".js", ".jsx", ".mjs", ".cjs"},
	},
	{
		Canonical:  LangRust,
		Aliases:    []string{"rs", "rust"},
		Extensions: []string{".rs"},
	},
	{
		Canonical:  LangC,
		Aliases:    []string{"c"},
		Extensions: []string{".c", ".h"},
	},
	{
		Canonical:  LangCPP,
		Aliases:    []string{"cpp", "c++", "cc", "cxx", "hpp", "hh", "hxx"},
		Extensions: []string{".cpp", ".cc", ".cxx", ".c++", ".hpp", ".hh", ".hxx"},
	},
	{
		Canonical:  LangJava,
		Aliases:    []string{"java"},
		Extensions: []string{".java"},
	},
	{
		Canonical:  LangSolidity,
		Aliases:    []string{"sol", "solidity"},
		Extensions: []string{".sol"},
	},
	{
		Canonical:  LangProtobuf,
		Aliases:    []string{"proto", "protobuf", "proto3"},
		Extensions: []string{".proto"},
	},
}

var (
	aliasToLang map[string]Lang
	extToLang   map[string]Lang
	specByLang  map[Lang]LangSpec
)

func init() {
	aliasToLang = make(map[string]Lang, 48)
	extToLang = make(map[string]Lang, 32)
	specByLang = make(map[Lang]LangSpec, len(langSpecs))
	for _, spec := range langSpecs {
		specByLang[spec.Canonical] = spec
		aliasToLang[strings.ToLower(string(spec.Canonical))] = spec.Canonical
		for _, alias := range spec.Aliases {
			aliasToLang[strings.ToLower(alias)] = spec.Canonical
		}
		for _, ext := range spec.Extensions {
			extToLang[strings.ToLower(ext)] = spec.Canonical
		}
	}
}

func cloneLangSpec(spec LangSpec) LangSpec {
	return LangSpec{
		Canonical:  spec.Canonical,
		Aliases:    append([]string(nil), spec.Aliases...),
		Extensions: append([]string(nil), spec.Extensions...),
	}
}

// LangSpecs returns defensive copies of all registered canonical language specs.
func LangSpecs() []LangSpec {
	out := make([]LangSpec, 0, len(langSpecs))
	for _, spec := range langSpecs {
		out = append(out, cloneLangSpec(spec))
	}
	return out
}

// LookupLangSpec resolves a canonical language name or alias to its LangSpec.
func LookupLangSpec(raw string) (LangSpec, bool) {
	norm := NormalizeLang(raw)
	if norm == "" {
		return LangSpec{}, false
	}
	spec, ok := specByLang[norm]
	if !ok {
		return LangSpec{}, false
	}
	return cloneLangSpec(spec), true
}

// NormalizeLang maps any known language name or alias (case- and whitespace-
// insensitive) to its canonical Lang value. Unrecognized non-empty inputs are
// returned lowercased and trimmed so callers can preserve directives like "auto"
// or custom extension keys.
func NormalizeLang(raw string) Lang {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return ""
	}
	if canon, ok := aliasToLang[norm]; ok {
		return canon
	}
	return Lang(norm)
}

// LangFromExt resolves a file extension (with leading dot, case-insensitive)
// to its canonical Lang, or "" if unrecognized.
func LangFromExt(ext string) Lang {
	norm := strings.ToLower(strings.TrimSpace(ext))
	if norm == "" {
		return ""
	}
	return extToLang[norm]
}

// LangFromPath extracts the extension from path and returns its canonical Lang,
// or "" if unrecognized.
func LangFromPath(path string) Lang {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	return LangFromExt(filepath.Ext(trimmed))
}
