package identity

import (
	"fmt"
	"math"
	"testing"
)

func TestFormatAndParse_AllLanguagesAndDisambiguation(t *testing.T) {
	cases := []struct {
		name       string
		parts      Parts
		wantID     string
		wantSimple string
	}{
		{
			name: "go_method_pointer_receiver",
			parts: Parts{
				Lang:       LangGo,
				ModuleID:   "github.com/org/repo/core",
				SymbolPath: "(*BlockChain).InsertChain",
			},
			wantID:     "go:github.com/org/repo/core:(*BlockChain).InsertChain",
			wantSimple: "InsertChain",
		},
		{
			name: "go_multi_init",
			parts: Parts{
				Lang:        LangGo,
				ModuleID:    "github.com/org/repo/core",
				SymbolPath:  "init",
				LocalDisamb: "core/init_metrics.go:1",
			},
			wantID:     "go:github.com/org/repo/core:init@core/init_metrics.go:1",
			wantSimple: "init",
		},
		{
			name: "go_local_type",
			parts: Parts{
				Lang:        LangGo,
				ModuleID:    "github.com/org/repo/tx",
				SymbolPath:  "Validate.localConfig",
				LocalDisamb: "tx/validate.go:42",
			},
			wantID:     "go:github.com/org/repo/tx:Validate.localConfig@tx/validate.go:42",
			wantSimple: "localConfig",
		},
		{
			name: "go_external_with_version",
			parts: Parts{
				Lang:       LangGo,
				ModuleID:   "github.com/pkg/errors@v0.9.1",
				SymbolPath: "Wrap",
			},
			wantID:     "go:github.com/pkg/errors@v0.9.1:Wrap",
			wantSimple: "Wrap",
		},
		{
			name: "python_method",
			parts: Parts{
				Lang:       LangPython,
				ModuleID:   "app.services.auth",
				SymbolPath: "TokenManager.verify",
			},
			wantID:     "py:app.services.auth:TokenManager.verify",
			wantSimple: "verify",
		},
		{
			name: "typescript_method",
			parts: Parts{
				Lang:       LangTS,
				ModuleID:   "src/api/client.ts",
				SymbolPath: "HttpClient.fetchUser",
			},
			wantID:     "ts:src/api/client.ts:HttpClient.fetchUser",
			wantSimple: "fetchUser",
		},
		{
			name: "rust_trait_impl",
			parts: Parts{
				Lang:       LangRust,
				ModuleID:   "my_crate::net::codec",
				SymbolPath: "<FrameCodec as Decoder>::decode",
			},
			wantID:     "rs:my_crate::net::codec:<FrameCodec as Decoder>::decode",
			wantSimple: "decode",
		},
		{
			name: "c_external",
			parts: Parts{
				Lang:       LangC,
				ModuleID:   "extern",
				SymbolPath: "secp256k1_ecdsa_verify",
			},
			wantID:     "c:extern:secp256k1_ecdsa_verify",
			wantSimple: "secp256k1_ecdsa_verify",
		},
		{
			name: "c_static_tu",
			parts: Parts{
				Lang:       LangC,
				ModuleID:   "tu:crypto/sha256.c",
				SymbolPath: "compress_block",
			},
			wantID:     "c:tu:crypto/sha256.c:compress_block",
			wantSimple: "compress_block",
		},
		{
			name: "c_static_local_disamb",
			parts: Parts{
				Lang:        LangC,
				ModuleID:    "tu:crypto/sha256.c",
				SymbolPath:  "helper",
				LocalDisamb: "crypto/sha256.c:88",
			},
			wantID:     "c:tu:crypto/sha256.c:helper@crypto/sha256.c:88",
			wantSimple: "helper",
		},
		{
			name: "cpp_overload",
			parts: Parts{
				Lang:        LangCPP,
				ModuleID:    "tu:net/router.cc",
				SymbolPath:  "net::Router::dispatch",
				OverloadSig: "(const Request&,Response&)",
			},
			wantID:     "cpp:tu:net/router.cc:net::Router::dispatch#(const Request&,Response&)",
			wantSimple: "dispatch",
		},
		{
			name: "java_overload",
			parts: Parts{
				Lang:        LangJava,
				ModuleID:    "com.acme.pay.LedgerService",
				SymbolPath:  "LedgerService.transfer",
				OverloadSig: "(java.lang.String,long)",
			},
			wantID:     "java:com.acme.pay.LedgerService:LedgerService.transfer#(java.lang.String,long)",
			wantSimple: "transfer",
		},
		{
			name: "solidity_overload_and_disamb",
			parts: Parts{
				Lang:        LangSol,
				ModuleID:    "contracts/Vault.sol",
				SymbolPath:  "Vault.deposit",
				OverloadSig: "(uint256,address)",
				LocalDisamb: "contracts/Vault.sol:54",
			},
			wantID:     "sol:contracts/Vault.sol:Vault.deposit#(uint256,address)@contracts/Vault.sol:54",
			wantSimple: "deposit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotID := Format(tc.parts)
			if gotID != tc.wantID {
				t.Fatalf("Format() = %q, want %q", gotID, tc.wantID)
			}
			parsed, err := Parse(gotID)
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", gotID, err)
			}
			if parsed != tc.parts {
				t.Fatalf("Parse(%q) = %+v, want %+v", gotID, parsed, tc.parts)
			}
			if gotSimple := SimpleName(parsed.SymbolPath); gotSimple != tc.wantSimple {
				t.Fatalf("SimpleName(%q) = %q, want %q", parsed.SymbolPath, gotSimple, tc.wantSimple)
			}
		})
	}
}

func TestParse_Errors(t *testing.T) {
	bad := []string{
		"",
		"go",
		"unknown:mod:sym",
		"go:",
		"go:mod",
		"go::sym",
		"go:mod:",
		"go:mod:sym#",
		"go:mod:sym@",
		"go:mod:#sig",
		"go:mod:@file:1",
		"c:tu:file.c",
	}
	for _, id := range bad {
		if p, err := Parse(id); err == nil {
			t.Fatalf("Parse(%q) succeeded (%+v), expected error", id, p)
		}
	}
}

func TestSimpleName_EdgeCases(t *testing.T) {
	if got := SimpleName(""); got != "" {
		t.Fatalf("SimpleName(\"\") = %q, want \"\"", got)
	}
	if got := SimpleName("Map[pkg.Key]"); got != "Map[pkg.Key]" {
		t.Fatalf("SimpleName(\"Map[pkg.Key]\") = %q, want \"Map[pkg.Key]\"", got)
	}
	if got := SimpleName("std::map<int, std::string>::insert#(const int&)"); got != "insert" {
		t.Fatalf("SimpleName(C++ template) = %q, want \"insert\"", got)
	}
	if got := SimpleName("init@core/init_metrics.go:1"); got != "init" {
		t.Fatalf("SimpleName(with disamb) = %q, want \"init\"", got)
	}
}

func TestSymPK_ZeroCollisionsAcross10000SyntheticIDs(t *testing.T) {
	const count = 10000
	seen := make(map[int64]string, count)
	langs := []string{LangGo, LangPython, LangTS, LangRust, LangC, LangCPP, LangJava}
	for i := 0; i < count; i++ {
		lang := langs[i%len(langs)]
		id := Format(Parts{
			Lang:        lang,
			ModuleID:    fmt.Sprintf("org/repo/pkg%d", i/10),
			SymbolPath:  fmt.Sprintf("Type%d.Method%d", i%50, i),
			OverloadSig: fmt.Sprintf("(arg%d)", i%7),
			LocalDisamb: fmt.Sprintf("file_%d.src:%d", i%20, i+1),
		})
		pk := SymPK(id)
		if pk <= 0 || pk > math.MaxInt64 {
			t.Fatalf("SymPK(%q) = %d out of signed 63-bit positive range", id, pk)
		}
		if pk2 := SymPK(id); pk2 != pk {
			t.Fatalf("SymPK(%q) not deterministic: %d != %d", id, pk, pk2)
		}
		if prev, dup := seen[pk]; dup {
			t.Fatalf("SymPK collision at i=%d: %q and %q both hashed to %d", i, prev, id, pk)
		}
		seen[pk] = id
	}
}

func TestFileID_DeterministicAndScoped(t *testing.T) {
	id1 := FileID(1, "core/txpool/txpool.go")
	id2 := FileID(1, "core/txpool/txpool.go")
	id3 := FileID(2, "core/txpool/txpool.go")
	id4 := FileID(1, "core/txpool/legacypool.go")

	if id1 <= 0 || id3 <= 0 || id4 <= 0 {
		t.Fatalf("FileID returned non-positive ID: %d, %d, %d", id1, id3, id4)
	}
	if id1 != id2 {
		t.Fatalf("FileID not deterministic: %d != %d", id1, id2)
	}
	if id1 == id3 {
		t.Fatalf("FileID did not vary by viewGen: %d == %d", id1, id3)
	}
	if id1 == id4 {
		t.Fatalf("FileID did not vary by filePath: %d == %d", id1, id4)
	}
}

func TestSymPKForGen_ScopedAndDeterministic(t *testing.T) {
	symID := "go:example.com/app/core:(*BlockChain).InsertChain"
	pk0 := SymPKForGen(0, symID)
	if pk0 != SymPK(symID) {
		t.Fatalf("SymPKForGen(0) = %d != SymPK = %d", pk0, SymPK(symID))
	}
	pk1a := SymPKForGen(1, symID)
	pk1b := SymPKForGen(1, symID)
	pk2 := SymPKForGen(2, symID)
	pk3 := SymPKForGen(3, symID)
	if pk1a <= 0 || pk2 <= 0 || pk3 <= 0 {
		t.Fatalf("SymPKForGen returned non-positive PK: %d, %d, %d", pk1a, pk2, pk3)
	}
	if pk1a != pk1b {
		t.Fatalf("SymPKForGen(1) not deterministic: %d != %d", pk1a, pk1b)
	}
	if pk1a == pk0 || pk1a == pk2 || pk2 == pk3 || pk1a == pk3 {
		t.Fatalf("SymPKForGen collided across generations: g0=%d g1=%d g2=%d g3=%d", pk0, pk1a, pk2, pk3)
	}

	// Verify zero collisions across 5000 symbols x 3 generations.
	const n = 5000
	seen := make(map[int64]string, n*3)
	for gen := int64(1); gen <= 3; gen++ {
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("go:example.com/pkg%d:Type%d.Method%d", i/20, i%10, i)
			pk := SymPKForGen(gen, id)
			if pk <= 0 || pk > math.MaxInt64 {
				t.Fatalf("SymPKForGen(%d, %q) = %d out of range", gen, id, pk)
			}
			key := fmt.Sprintf("gen%d:%s", gen, id)
			if prev, dup := seen[pk]; dup {
				t.Fatalf("collision between %s and %s on pk=%d", prev, key, pk)
			}
			seen[pk] = key
		}
	}
}
