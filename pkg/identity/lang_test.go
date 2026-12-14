package identity

import (
	"slices"
	"testing"
)

func TestNormalizeLang(t *testing.T) {
	cases := []struct {
		raw  string
		want Lang
	}{
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: "go", want: LangGo},
		{raw: "  GOLANG  ", want: LangGo},
		{raw: "py", want: LangPython},
		{raw: "Python", want: LangPython},
		{raw: "python3", want: LangPython},
		{raw: "ts", want: LangTypeScript},
		{raw: "TypeScript", want: LangTS},
		{raw: "tsx", want: LangTypeScript},
		{raw: "mts", want: LangTS},
		{raw: "cts", want: LangTS},
		{raw: "js", want: LangJavaScript},
		{raw: "JavaScript", want: LangJS},
		{raw: "jsx", want: LangJavaScript},
		{raw: "mjs", want: LangJS},
		{raw: "cjs", want: LangJS},
		{raw: "rs", want: LangRust},
		{raw: "Rust", want: LangRust},
		{raw: "c", want: LangC},
		{raw: "C", want: LangC},
		{raw: "cpp", want: LangCPP},
		{raw: "C++", want: LangCPP},
		{raw: "cc", want: LangCPP},
		{raw: "cxx", want: LangCPP},
		{raw: "hpp", want: LangCPP},
		{raw: "hh", want: LangCPP},
		{raw: "hxx", want: LangCPP},
		{raw: "java", want: LangJava},
		{raw: "JAVA", want: LangJava},
		{raw: "sol", want: LangSolidity},
		{raw: "Solidity", want: LangSol},
		{raw: "proto", want: LangProtobuf},
		{raw: "Protobuf", want: LangProto},
		{raw: "AUTO", want: Lang("auto")},
		{raw: "  Kotlin  ", want: Lang("kotlin")},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got := NormalizeLang(tc.raw)
			if got != tc.want {
				t.Fatalf("NormalizeLang(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestLangFromExtAndPath(t *testing.T) {
	extCases := []struct {
		ext  string
		want Lang
	}{
		{ext: "", want: ""},
		{ext: "   ", want: ""},
		{ext: "go", want: ""},
		{ext: ".go", want: LangGo},
		{ext: " .GO ", want: LangGo},
		{ext: ".py", want: LangPython},
		{ext: ".pyi", want: LangPython},
		{ext: ".ts", want: LangTypeScript},
		{ext: ".tsx", want: LangTypeScript},
		{ext: ".mts", want: LangTS},
		{ext: ".cts", want: LangTS},
		{ext: ".js", want: LangJavaScript},
		{ext: ".jsx", want: LangJavaScript},
		{ext: ".mjs", want: LangJS},
		{ext: ".cjs", want: LangJS},
		{ext: ".rs", want: LangRust},
		{ext: ".c", want: LangC},
		{ext: ".h", want: LangC},
		{ext: ".cpp", want: LangCPP},
		{ext: ".cc", want: LangCPP},
		{ext: ".cxx", want: LangCPP},
		{ext: ".c++", want: LangCPP},
		{ext: ".hpp", want: LangCPP},
		{ext: ".hh", want: LangCPP},
		{ext: ".hxx", want: LangCPP},
		{ext: ".java", want: LangJava},
		{ext: ".sol", want: LangSolidity},
		{ext: ".proto", want: LangProtobuf},
		{ext: ".txt", want: ""},
		{ext: ".md", want: ""},
	}

	for _, tc := range extCases {
		if got := LangFromExt(tc.ext); got != tc.want {
			t.Fatalf("LangFromExt(%q) = %q, want %q", tc.ext, got, tc.want)
		}
	}

	pathCases := []struct {
		path string
		want Lang
	}{
		{path: "", want: ""},
		{path: "src/app/Main.JAVA", want: LangJava},
		{path: "pkg/mod/server.go", want: LangGo},
		{path: "web/index.tsx", want: LangTypeScript},
		{path: "web/legacy.cjs", want: LangJavaScript},
		{path: "native/engine.hpp", want: LangCPP},
		{path: "native/hash.h", want: LangC},
		{path: "README.md", want: ""},
	}
	for _, tc := range pathCases {
		if got := LangFromPath(tc.path); got != tc.want {
			t.Fatalf("LangFromPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestLangSpecs_RegistryAndDefensiveCopy(t *testing.T) {
	specs := LangSpecs()
	if len(specs) != 10 {
		t.Fatalf("LangSpecs() len = %d, want 10", len(specs))
	}

	seen := make(map[Lang]bool, len(specs))
	for _, s := range specs {
		if !s.Canonical.IsValid() {
			t.Fatalf("spec canonical %q not IsValid()", s.Canonical)
		}
		if s.Canonical.String() != string(s.Canonical) {
			t.Fatalf("String() mismatch for %q", s.Canonical)
		}
		if len(s.Aliases) == 0 || len(s.Extensions) == 0 {
			t.Fatalf("spec %q missing aliases or extensions: %+v", s.Canonical, s)
		}
		if seen[s.Canonical] {
			t.Fatalf("duplicate spec canonical %q", s.Canonical)
		}
		seen[s.Canonical] = true
	}

	// Mutating returned slice must not corrupt package-level registry.
	specs[0].Aliases[0] = "corrupted"
	specs[0].Extensions[0] = ".corrupted"
	if got := NormalizeLang("golang"); got != LangGo {
		t.Fatalf("registry mutated via LangSpecs(): NormalizeLang(golang) = %q", got)
	}

	pySpec, ok := LookupLangSpec("Python")
	if !ok || pySpec.Canonical != LangPython || !slices.Contains(pySpec.Extensions, ".py") {
		t.Fatalf("LookupLangSpec(Python) = (%+v, %v)", pySpec, ok)
	}
	pySpec.Aliases[0] = "mutated"
	pySpec2, ok := LookupLangSpec("py")
	if !ok || pySpec2.Aliases[0] == "mutated" {
		t.Fatalf("LookupLangSpec returned shared alias slice: %+v", pySpec2)
	}

	if _, ok := LookupLangSpec("unknown-lang"); ok {
		t.Fatalf("LookupLangSpec(unknown-lang) unexpectedly succeeded")
	}
	if _, ok := LookupLangSpec(""); ok {
		t.Fatalf("LookupLangSpec(\"\") unexpectedly succeeded")
	}
	if Lang("auto").IsValid() {
		t.Fatalf("Lang(\"auto\").IsValid() = true, want false")
	}
}
