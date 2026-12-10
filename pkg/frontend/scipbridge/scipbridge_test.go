package scipbridge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestWireRoundTripAndImportSCIP_MultiLanguage(t *testing.T) {
	// Construct a realistic multi-language SCIP Index covering TS, Python, Rust, and Java.
	idx := Index{
		Metadata: Metadata{
			Version: 1,
			ToolInfo: ToolInfo{
				Name:      "cks-test-scip",
				Version:   "0.1.0",
				Arguments: []string{"--index"},
			},
			ProjectRoot:          "file:///workspace",
			TextDocumentEncoding: 1,
		},
		Documents: []Document{
			{
				Language:     "typescript",
				RelativePath: "src/api/client.ts",
				Symbols: []SymbolInformation{
					{
						Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#",
						Kind:        SymbolKindClass,
						DisplayName: "HttpClient",
						Relationships: []Relationship{
							{
								Symbol:           "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`ClientIface`#",
								IsImplementation: true,
							},
						},
					},
					{
						Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#endpoint.",
						Kind:        SymbolKindField,
						DisplayName: "endpoint",
					},
					{
						Symbol:          "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#fetchUser().",
						Kind:            SymbolKindMethod,
						DisplayName:     "fetchUser",
						EnclosingSymbol: "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#",
						SignatureDocumentation: &Document{
							Text: "fetchUser(id: string): Promise<User>",
						},
					},
					{
						Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`doRequest`().",
						Kind:        SymbolKindFunction,
						DisplayName: "doRequest",
					},
				},
				Occurrences: []Occurrence{
					{
						Range:          []int32{2, 0, 20, 1},
						EnclosingRange: []int32{2, 0, 20, 1},
						Symbol:         "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#",
						SymbolRoles:    RoleDefinition,
					},
					{
						Range:       []int32{3, 2, 3, 10},
						Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#endpoint.",
						SymbolRoles: RoleDefinition,
					},
					{
						Range:          []int32{5, 2, 12, 3},
						EnclosingRange: []int32{5, 2, 12, 3},
						Symbol:         "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#fetchUser().",
						SymbolRoles:    RoleDefinition,
					},
					{
						Range:       []int32{6, 9, 17},
						Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`HttpClient`#endpoint.",
						SymbolRoles: RoleWriteAccess,
					},
					{
						Range:       []int32{7, 11, 20},
						Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`doRequest`().",
						SymbolRoles: RoleReadAccess,
					},
					{
						Range:          []int32{22, 0, 25, 1},
						EnclosingRange: []int32{22, 0, 25, 1},
						Symbol:         "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`doRequest`().",
						SymbolRoles:    RoleDefinition,
					},
				},
			},
			{
				Language:     "python",
				RelativePath: "app/services/auth.py",
				Symbols: []SymbolInformation{
					{
						Symbol:      "scip-python python acme 0.1.0 app/services/auth/`TokenManager`#",
						Kind:        SymbolKindClass,
						DisplayName: "TokenManager",
					},
					{
						Symbol:      "scip-python python acme 0.1.0 app/services/auth/`TokenManager`#verify().",
						Kind:        SymbolKindMethod,
						DisplayName: "verify",
					},
				},
				Occurrences: []Occurrence{
					{
						Range:       []int32{1, 6, 18},
						Symbol:      "scip-python python acme 0.1.0 app/services/auth/`TokenManager`#",
						SymbolRoles: RoleDefinition,
					},
					{
						Range:          []int32{2, 4, 6, 20},
						EnclosingRange: []int32{2, 4, 6, 20},
						Symbol:         "scip-python python acme 0.1.0 app/services/auth/`TokenManager`#verify().",
						SymbolRoles:    RoleDefinition,
					},
				},
			},
			{
				Language:     "rust",
				RelativePath: "src/net/codec.rs",
				Symbols: []SymbolInformation{
					{
						Symbol:      "rust-analyzer cargo my_crate 0.1.0 net/codec/FrameCodec#",
						Kind:        SymbolKindStruct,
						DisplayName: "FrameCodec",
						Relationships: []Relationship{
							{
								Symbol:           "rust-analyzer cargo my_crate 0.1.0 net/codec/Decoder#",
								IsImplementation: true,
							},
						},
					},
					{
						Symbol:      "rust-analyzer cargo my_crate 0.1.0 net/codec/FrameCodec#decode().",
						Kind:        SymbolKindMethod,
						DisplayName: "decode",
					},
				},
				Occurrences: []Occurrence{
					{
						Range:       []int32{4, 11, 21},
						Symbol:      "rust-analyzer cargo my_crate 0.1.0 net/codec/FrameCodec#",
						SymbolRoles: RoleDefinition,
					},
					{
						Range:          []int32{8, 4, 14, 5},
						EnclosingRange: []int32{8, 4, 14, 5},
						Symbol:         "rust-analyzer cargo my_crate 0.1.0 net/codec/FrameCodec#decode().",
						SymbolRoles:    RoleDefinition,
					},
				},
			},
			{
				Language:     "java",
				RelativePath: "src/main/java/com/acme/pay/LedgerService.java",
				Symbols: []SymbolInformation{
					{
						Symbol:      "scip-java maven com.acme:pay 1.0.0 com/acme/pay/LedgerService#",
						Kind:        SymbolKindClass,
						DisplayName: "LedgerService",
					},
					{
						Symbol:      "scip-java maven com.acme:pay 1.0.0 com/acme/pay/LedgerService#transfer(+1).",
						Kind:        SymbolKindMethod,
						DisplayName: "transfer",
					},
				},
				Occurrences: []Occurrence{
					{
						Range:       []int32{3, 13, 26},
						Symbol:      "scip-java maven com.acme:pay 1.0.0 com/acme/pay/LedgerService#",
						SymbolRoles: RoleDefinition,
					},
					{
						Range:          []int32{4, 4, 9, 5},
						EnclosingRange: []int32{4, 4, 9, 5},
						Symbol:         "scip-java maven com.acme:pay 1.0.0 com/acme/pay/LedgerService#transfer(+1).",
						SymbolRoles:    RoleDefinition,
					},
				},
			},
		},
		ExternalSymbols: []SymbolInformation{
			{
				Symbol:      "scip-typescript npm acme 1.0.0 src/api/`client.ts`/`ClientIface`#",
				Kind:        SymbolKindInterface,
				DisplayName: "ClientIface",
			},
			{
				Symbol:      "rust-analyzer cargo my_crate 0.1.0 net/codec/Decoder#",
				Kind:        SymbolKindTrait,
				DisplayName: "Decoder",
			},
		},
	}

	raw := EncodeIndex(idx)
	if len(raw) == 0 {
		t.Fatal("EncodeIndex produced empty payload")
	}

	decoded, err := DecodeIndex(raw)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	if len(decoded.Documents) != 4 {
		t.Fatalf("decoded %d documents, want 4", len(decoded.Documents))
	}
	if decoded.Metadata.ToolInfo.Name != "cks-test-scip" {
		t.Fatalf("ToolInfo.Name = %q, want cks-test-scip", decoded.Metadata.ToolInfo.Name)
	}

	// Verify ImportSCIPFile path as well.
	tmpPath := filepath.Join(t.TempDir(), "index.scip")
	if err := os.WriteFile(tmpPath, raw, 0o644); err != nil {
		t.Fatalf("write temp scip file: %v", err)
	}
	unit, err := ImportSCIPFile(tmpPath, spi.BuildScope{ConfigID: "scip-multi"})
	if err != nil {
		t.Fatalf("ImportSCIPFile: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(unit.Symbols))
	for _, s := range unit.Symbols {
		if _, err := identity.Parse(s.SymbolID); err != nil {
			t.Fatalf("non-canonical SymbolID %q: %v", s.SymbolID, err)
		}
		if s.Provenance != spi.TierCompilerVerified {
			t.Fatalf("symbol %s provenance = %v, want TierCompilerVerified", s.SymbolID, s.Provenance)
		}
		symByID[s.SymbolID] = s
	}

	// Verify canonical SymbolIDs for all 4 languages + span 1-based conversion.
	tsFetch := "ts:src/api/client.ts:HttpClient.fetchUser"
	if s, ok := symByID[tsFetch]; !ok {
		t.Fatalf("missing TS symbol %q; got keys: %v", tsFetch, mapKeys(symByID))
	} else if s.StartLine != 6 || s.EndLine != 13 {
		t.Fatalf("TS fetchUser span = %d..%d, want 6..13", s.StartLine, s.EndLine)
	} else if s.Signature != "fetchUser(id: string): Promise<User>" {
		t.Fatalf("TS fetchUser signature = %q", s.Signature)
	}

	pyVerify := "py:app.services.auth:TokenManager.verify"
	if _, ok := symByID[pyVerify]; !ok {
		t.Fatalf("missing Python symbol %q; got keys: %v", pyVerify, mapKeys(symByID))
	}

	rsDecode := "rs:my_crate::net::codec:FrameCodec.decode"
	if _, ok := symByID[rsDecode]; !ok {
		t.Fatalf("missing Rust symbol %q; got keys: %v", rsDecode, mapKeys(symByID))
	}

	javaTransfer := "java:com.acme.pay:LedgerService.transfer#+1"
	if _, ok := symByID[javaTransfer]; !ok {
		t.Fatalf("missing Java symbol %q; got keys: %v", javaTransfer, mapKeys(symByID))
	}

	// Verify calls, field write, and implements edges at TierCompilerVerified.
	hasEdge := func(src string, kind model.EdgeKindID, dst string) bool {
		for _, e := range unit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if e.Provenance != spi.TierCompilerVerified {
					t.Fatalf("edge %s -> %s provenance = %v, want TierCompilerVerified", src, dst, e.Provenance)
				}
				return true
			}
		}
		return false
	}

	if !hasEdge(tsFetch, model.EdgeWritesField, "ts:src/api/client.ts:HttpClient.endpoint") {
		t.Fatalf("missing EdgeWritesField from fetchUser to endpoint; edges=%+v", unit.Edges)
	}
	if !hasEdge(tsFetch, model.EdgeCalls, "ts:src/api/client.ts:doRequest") {
		t.Fatalf("missing EdgeCalls from fetchUser to doRequest; edges=%+v", unit.Edges)
	}
	if !hasEdge("ts:src/api/client.ts:HttpClient", model.EdgeImplements, "ts:src/api/client.ts:ClientIface") {
		t.Fatalf("missing TS EdgeImplements; edges=%+v", unit.Edges)
	}
	if !hasEdge("rs:my_crate::net::codec:FrameCodec", model.EdgeImplements, "rs:my_crate::net::codec:Decoder") {
		t.Fatalf("missing Rust EdgeImplements; edges=%+v", unit.Edges)
	}
}

func TestCanonicalLang_TSModuleExtensions(t *testing.T) {
	cases := []struct {
		relPath string
		want    string
	}{
		{relPath: "src/esm.mts", want: identity.LangTS},
		{relPath: "src/cjs.cts", want: identity.LangTS},
		{relPath: "src/ESM.MTS", want: identity.LangTS},
		{relPath: "src/CJS.CTS", want: identity.LangTS},
		{relPath: "src/legacy.mjs", want: identity.LangJS},
		{relPath: "src/legacy.cjs", want: identity.LangJS},
	}
	for _, tc := range cases {
		if got := canonicalLang("", "", tc.relPath); got != tc.want {
			t.Errorf("canonicalLang(\"\", \"\", %q) = %q, want %q", tc.relPath, got, tc.want)
		}
	}
}

func mapKeys(m map[string]model.Symbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
