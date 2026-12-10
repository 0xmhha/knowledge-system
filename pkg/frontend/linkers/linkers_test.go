package linkers_test

import (
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/frontend/linkers"
	"github.com/0xmhha/knowledge-system/pkg/identity"
	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestLinkersAndFrontends_PurePkg(t *testing.T) {
	protoUnit := linkers.ParseProto(spi.ScopedFile{
		Path:     "api/tx.proto",
		Language: identity.LangProto,
		Layer:    model.LayerProduction,
	}, []byte("syntax = \"proto3\";\npackage txapi;\nservice TxService {\n  rpc Submit(Req) returns (Resp);\n}\n"))
	if len(protoUnit.Symbols) == 0 {
		t.Fatal("expected symbols from ParseProto")
	}

	solUnit := linkers.ParseSolidity(spi.ScopedFile{
		Path:     "contracts/Vault.sol",
		Language: identity.LangSol,
		Layer:    model.LayerProduction,
	}, []byte("pragma solidity ^0.8.0;\ncontract Vault {\n  function deposit() external {}\n}\n"))
	if len(solUnit.Symbols) == 0 {
		t.Fatal("expected symbols from ParseSolidity")
	}

	calls, err := linkers.ExtractCGoCallsFromSource([]byte("package c\nimport \"C\"\nfunc f() { C.foo() }\n"))
	if err != nil || len(calls) != 1 || calls[0].CFuncName != "foo" {
		t.Fatalf("ExtractCGoCallsFromSource = %+v (%v)", calls, err)
	}
}
