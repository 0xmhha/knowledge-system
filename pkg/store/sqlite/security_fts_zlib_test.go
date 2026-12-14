package sqlite

import (
	"bytes"
	"compress/zlib"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
)

func TestSanitizeFTSQuery_RRB28(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantExact string
		wantEmpty bool
	}{
		{
			name:      "empty_string",
			query:     "",
			wantEmpty: true,
		},
		{
			name:      "whitespace_only",
			query:     "   \t\n  ",
			wantEmpty: true,
		},
		{
			name:      "single_char_prefix_blocked",
			query:     "a*",
			wantEmpty: true,
		},
		{
			name:      "unmatched_quotes_sanitized",
			query:     `"""unmatched`,
			wantExact: `"unmatched"*`,
		},
		{
			name:      "operators_stripped_and_token_quoted",
			query:     "NEAR/1 OR NOT (foo",
			wantExact: `"foo"*`,
		},
		{
			name:      "operators_only_blocked",
			query:     "AND OR NOT NEAR",
			wantEmpty: true,
		},
		{
			name:      "normal_single_word",
			query:     "Promote",
			wantExact: `"Promote"*`,
		},
		{
			name:      "normal_multi_word",
			query:     "auth handler",
			wantExact: `"auth"* OR "handler"*`,
		},
		{
			name:      "qualified_name_and_dedup",
			query:     "pkg.Foo_Bar foo_bar*",
			wantExact: `"pkg"* OR "Foo_Bar"*`,
		},
		{
			name:      "embedded_operators_and_quotes",
			query:     `foo^bar+baz"qux`,
			wantExact: `"foo"* OR "bar"* OR "baz"* OR "qux"*`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeFTSQuery(tc.query)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("sanitizeFTSQuery(%q) = %q, want empty", tc.query, got)
				}
				return
			}
			if got != tc.wantExact {
				t.Fatalf("sanitizeFTSQuery(%q) = %q, want %q", tc.query, got, tc.wantExact)
			}
		})
	}
}

func TestSearchSymbolFTS_HardenedAgainstMalformedAndPrefixDoS_RRB28(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "fts_sec.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	vg, err := st.BeginViewGen(0, "fts-sec", false)
	if err != nil {
		t.Fatalf("BeginViewGen: %v", err)
	}
	fileID := identity.FileID(vg, "pkg/auth/handler.go")
	if err := st.InsertFileBlobs([]model.FileBlob{
		{
			FileID:   fileID,
			ViewGen:  vg,
			FilePath: "pkg/auth/handler.go",
			Language: "go",
			Layer:    model.LayerProduction,
			Content:  []byte("package auth\nfunc AuthHandler() {}\nfunc UnmatchedToken() {}\nfunc FooTarget() {}\n"),
		},
	}); err != nil {
		t.Fatalf("InsertFileBlobs: %v", err)
	}
	syms := []model.Symbol{
		{
			SymPK:         identity.SymPK("go:pkg/auth:AuthHandler"),
			ViewGen:       vg,
			SymbolID:      "go:pkg/auth:AuthHandler",
			Language:      "go",
			Kind:          "callable",
			Name:          "AuthHandler",
			SimpleName:    "AuthHandler",
			QualifiedName: "auth.AuthHandler",
			FileID:        fileID,
			StartLine:     2,
			EndLine:       2,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			SearchTokens:  "auth handler",
		},
		{
			SymPK:         identity.SymPK("go:pkg/other:UnmatchedToken"),
			ViewGen:       vg,
			SymbolID:      "go:pkg/other:UnmatchedToken",
			Language:      "go",
			Kind:          "callable",
			Name:          "UnmatchedToken",
			SimpleName:    "UnmatchedToken",
			QualifiedName: "other.UnmatchedToken",
			FileID:        fileID,
			StartLine:     3,
			EndLine:       3,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			SearchTokens:  "unmatched token",
		},
		{
			SymPK:         identity.SymPK("go:pkg/other:FooTarget"),
			ViewGen:       vg,
			SymbolID:      "go:pkg/other:FooTarget",
			Language:      "go",
			Kind:          "callable",
			Name:          "FooTarget",
			SimpleName:    "FooTarget",
			QualifiedName: "other.FooTarget",
			FileID:        fileID,
			StartLine:     4,
			EndLine:       4,
			Layer:         model.LayerProduction,
			Provenance:    model.TierCompilerVerified,
			SearchTokens:  "foo target",
		},
	}
	if err := st.InsertSymbols(syms); err != nil {
		t.Fatalf("InsertSymbols: %v", err)
	}
	if err := st.RebuildSymbolFTS(vg); err != nil {
		t.Fatalf("RebuildSymbolFTS: %v", err)
	}
	if err := st.PublishViewGen(vg); err != nil {
		t.Fatalf("PublishViewGen: %v", err)
	}

	// Queries that previously caused FTS5 syntax errors or single-char prefix scans.
	for _, bad := range []string{"a*", "", "   ", "???", "AND OR NOT NEAR", `"`, `()[]*`} {
		hits, err := st.SearchSymbolFTS(vg, bad, model.LayerProduction, 10)
		if err != nil {
			t.Fatalf("SearchSymbolFTS(%q) returned unexpected error: %v", bad, err)
		}
		if len(hits) != 0 {
			t.Fatalf("SearchSymbolFTS(%q) returned %d hits, want 0", bad, len(hits))
		}
	}

	// Malformed quote / operator queries safely resolve valid tokens without SQLite errors.
	hitsUnmatched, err := st.SearchSymbolFTS(vg, `"""unmatched`, model.LayerProduction, 10)
	if err != nil || len(hitsUnmatched) != 1 || hitsUnmatched[0].Symbol.Name != "UnmatchedToken" {
		t.Fatalf("SearchSymbolFTS(\"\"\"unmatched) = (%+v, %v), want UnmatchedToken", hitsUnmatched, err)
	}

	hitsOp, err := st.SearchSymbolFTS(vg, "NEAR/1 OR NOT (foo", model.LayerProduction, 10)
	if err != nil || len(hitsOp) != 1 || hitsOp[0].Symbol.Name != "FooTarget" {
		t.Fatalf("SearchSymbolFTS(NEAR/1 OR NOT (foo) = (%+v, %v), want FooTarget", hitsOp, err)
	}

	// Normal multi-word query continues to match cleanly.
	hitsMulti, err := st.SearchSymbolFTS(vg, "auth handler", model.LayerProduction, 10)
	if err != nil || len(hitsMulti) != 1 || hitsMulti[0].Symbol.Name != "AuthHandler" {
		t.Fatalf("SearchSymbolFTS(auth handler) = (%+v, %v), want AuthHandler", hitsMulti, err)
	}
}

func TestDecompressBlob_ZlibBombCap_RRB31(t *testing.T) {
	// Compress 33 MiB of zeros (exceeds 32 MiB maxDecompressedBlobBytes) into a tiny ~33 KiB CKB1 zlib payload.
	const bombChunks = 33
	var buf bytes.Buffer
	buf.WriteString(blobMagic)
	buf.WriteByte(BlobCodecZlib)
	zw := zlib.NewWriter(&buf)
	zeroChunk := make([]byte, 1<<20)
	for i := 0; i < bombChunks; i++ {
		if _, err := zw.Write(zeroChunk); err != nil {
			t.Fatalf("zlib write chunk %d: %v", i, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	bombBlob := buf.Bytes()
	if len(bombBlob) >= 256*1024 {
		t.Fatalf("expected highly compressed bomb payload (<256 KiB), got %d bytes", len(bombBlob))
	}

	out, err := DecompressBlob(bombBlob)
	if !errors.Is(err, ErrBlobTooLarge) {
		t.Fatalf("DecompressBlob(33 MiB bomb) = (len=%d, err=%v), want ErrBlobTooLarge", len(out), err)
	}
	if out != nil {
		t.Fatalf("expected nil slice on ErrBlobTooLarge, got len=%d", len(out))
	}

	// Boundary: raw codec above 32 MiB must also fail closed with ErrBlobTooLarge.
	oversizedRaw := make([]byte, blobHeaderLen+int(maxDecompressedBlobBytes)+1)
	copy(oversizedRaw[:4], blobMagic)
	oversizedRaw[4] = BlobCodecRaw
	if _, err := DecompressBlob(oversizedRaw); !errors.Is(err, ErrBlobTooLarge) {
		t.Fatalf("DecompressBlob(raw >32 MiB) err = %v, want ErrBlobTooLarge", err)
	}

	// Normal payload round-trip still succeeds cleanly.
	normal := []byte(strings.Repeat("package main\nfunc main() {}\n", 100))
	comp, err := CompressBlob(normal)
	if err != nil {
		t.Fatalf("CompressBlob: %v", err)
	}
	decomp, err := DecompressBlob(comp)
	if err != nil {
		t.Fatalf("DecompressBlob(normal): %v", err)
	}
	if !bytes.Equal(decomp, normal) {
		t.Fatalf("round-trip mismatch on normal blob")
	}
}
