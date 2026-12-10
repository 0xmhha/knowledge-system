package linkers_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/identity"
	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	ccfe "github.com/0xmhha/knowledge-system/internal/frontends/cc"
	gofe "github.com/0xmhha/knowledge-system/internal/frontends/golang"
	"github.com/0xmhha/knowledge-system/internal/frontends/linkers"
	tsfe "github.com/0xmhha/knowledge-system/internal/frontends/typescript"
	goscope "github.com/0xmhha/knowledge-system/internal/scope/golang"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func TestProtoGRPCLinker_EndToEndOrchestrator(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeLinkerFile(t, filepath.Join(root, "go.mod"), "module example.com/xlgrpc\n\ngo 1.24\n")
	writeLinkerFile(t, filepath.Join(root, "api/tx.proto"), `syntax = "proto3";
package txapi;

message SubmitTxRequest {
  uint64 gas_tip_cap = 1;
}

message SubmitTxResponse {
  string tx_hash = 1;
}

service TxService {
  rpc SubmitTx(SubmitTxRequest) returns (SubmitTxResponse);
}
`)
	writeLinkerFile(t, filepath.Join(root, "server/tx_server.go"), `package server

type TxServer struct{}

func (s *TxServer) SubmitTx(gasTipCap uint64) string {
	return "0xabc"
}
`)
	writeLinkerFile(t, filepath.Join(root, "web/src/api/txClient.ts"), `export class TxApiClient {
  async submitTx(gasTipCap: number): Promise<string> {
    return String(gasTipCap);
  }
}
`)

	goScope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("go Extract: %v", err)
	}
	scope := goScope
	scope.Files = append(scope.Files,
		spi.ScopedFile{
			Path:     "api/tx.proto",
			AbsPath:  filepath.Join(root, "api/tx.proto"),
			Language: identity.LangProto,
			Layer:    model.LayerProduction,
		},
		spi.ScopedFile{
			Path:     "web/src/api/txClient.ts",
			AbsPath:  filepath.Join(root, "web/src/api/txClient.ts"),
			Language: identity.LangTS,
			Layer:    model.LayerProduction,
		},
	)

	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())
	ts := tsfe.NewFrontend()
	defer func() { _ = ts.Close() }()
	reg.RegisterFrontend(ts)
	reg.RegisterFrontend(linkers.NewProtoFrontend())
	reg.RegisterLinker(linkers.NewProtoGRPCLinker())

	store := openMigratedStore(t, "proto_grpc.db")
	defer func() { _ = store.Close() }()

	orch := merge.NewOrchestrator(store, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold(Proto+Go+TS): %v", err)
	}
	t.Logf("Proto+Go+TS BuildCold: viewGen=%d symbols=%d edges=%d", rep.ViewGen, rep.SymbolsWritten, rep.EdgesWritten)

	edges := queryDBEdges(t, store, rep.ViewGen)
	assertDBEdge(t, edges, "proto:api/tx.proto:SubmitTxRequest", model.EdgeContains, "proto:api/tx.proto:SubmitTxRequest.gas_tip_cap", "proto_field")
	assertDBEdge(t, edges, "proto:api/tx.proto:SubmitTxResponse", model.EdgeContains, "proto:api/tx.proto:SubmitTxResponse.tx_hash", "proto_field")
	assertDBEdge(t, edges, "proto:api/tx.proto:TxService.SubmitTx", model.EdgeUsesType, "proto:api/tx.proto:SubmitTxRequest", "proto_rpc_param")
	assertDBEdge(t, edges, "proto:api/tx.proto:TxService.SubmitTx", model.EdgeUsesType, "proto:api/tx.proto:SubmitTxResponse", "proto_rpc_param")
	assertDBEdge(t, edges, "go:example.com/xlgrpc/server:(*TxServer).SubmitTx", model.EdgeServes, "proto:api/tx.proto:TxService.SubmitTx", "proto_grpc")
	assertDBEdge(t, edges, "ts:web/src/api/txClient.ts:TxApiClient.submitTx", model.EdgeRequests, "proto:api/tx.proto:TxService.SubmitTx", "proto_grpc")
}

func TestProtoGRPCLinker_FourHopChainAndPascalCamelClient(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeLinkerFile(t, filepath.Join(root, "go.mod"), "module example.com/xlgrpc4\n\ngo 1.24\n")
	// Declare service BEFORE messages (forward reference) and split across imported proto files.
	writeLinkerFile(t, filepath.Join(root, "api/types.proto"), `syntax = "proto3";
package rpcapi;

message QueryBalanceRequest {
  string account = 1;
}

message QueryBalanceResponse {
  uint64 wei = 1;
}
`)
	writeLinkerFile(t, filepath.Join(root, "api/node.proto"), `syntax = "proto3";
package rpcapi;
import "api/types.proto";

service NodeService {
  rpc QueryBalance(rpcapi.QueryBalanceRequest) returns (QueryBalanceResponse);
  rpc SubmitOrder(SubmitOrderRequest) returns (SubmitOrderResponse);
}

message SubmitOrderRequest {
  uint64 max_fee = 1;
}

message SubmitOrderResponse {
  string order_id = 1;
}
`)
	writeLinkerFile(t, filepath.Join(root, "server/node_server.go"), `package server

type NodeServer struct{}

func (s *NodeServer) QueryBalance(account string) uint64 { return 42 }
func (s *NodeServer) SubmitOrder(maxFee uint64) string   { return "ord-1" }
`)
	writeLinkerFile(t, filepath.Join(root, "web/src/api/nodeClient.ts"), `export class NodeGrpcClient {
  async QueryBalance(account: string): Promise<number> {
    return 42;
  }
  async submitOrder(maxFee: number): Promise<string> {
    return String(maxFee);
  }
}

export async function runCheckout(client: NodeGrpcClient): Promise<void> {
  await client.submitOrder(100);
}
`)

	goScope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("go Extract: %v", err)
	}
	scope := goScope
	scope.Files = append(scope.Files,
		spi.ScopedFile{
			Path:     "api/types.proto",
			AbsPath:  filepath.Join(root, "api/types.proto"),
			Language: identity.LangProto,
			Layer:    model.LayerProduction,
		},
		spi.ScopedFile{
			Path:     "api/node.proto",
			AbsPath:  filepath.Join(root, "api/node.proto"),
			Language: identity.LangProto,
			Layer:    model.LayerProduction,
		},
		spi.ScopedFile{
			Path:     "web/src/api/nodeClient.ts",
			AbsPath:  filepath.Join(root, "web/src/api/nodeClient.ts"),
			Language: identity.LangTS,
			Layer:    model.LayerProduction,
		},
	)

	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())
	ts := tsfe.NewFrontend()
	defer func() { _ = ts.Close() }()
	reg.RegisterFrontend(ts)
	reg.RegisterFrontend(linkers.NewProtoFrontend())
	reg.RegisterLinker(linkers.NewProtoGRPCLinker())

	store := openMigratedStore(t, "proto_4hop.db")
	defer func() { _ = store.Close() }()

	orch := merge.NewOrchestrator(store, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}

	edges := queryDBEdges(t, store, rep.ViewGen)
	// Hop 1: ProtoMessage -[contains/proto_field]-> ProtoField
	assertDBEdge(t, edges, "proto:api/types.proto:QueryBalanceRequest", model.EdgeContains, "proto:api/types.proto:QueryBalanceRequest.account", "proto_field")
	assertDBEdge(t, edges, "proto:api/node.proto:SubmitOrderRequest", model.EdgeContains, "proto:api/node.proto:SubmitOrderRequest.max_fee", "proto_field")
	// Hop 2: ProtoRPC -[uses_type/proto_rpc_param]-> ProtoMessage (cross-file and forward-declared)
	assertDBEdge(t, edges, "proto:api/node.proto:NodeService.QueryBalance", model.EdgeUsesType, "proto:api/types.proto:QueryBalanceRequest", "proto_rpc_param")
	assertDBEdge(t, edges, "proto:api/node.proto:NodeService.QueryBalance", model.EdgeUsesType, "proto:api/types.proto:QueryBalanceResponse", "proto_rpc_param")
	assertDBEdge(t, edges, "proto:api/node.proto:NodeService.SubmitOrder", model.EdgeUsesType, "proto:api/node.proto:SubmitOrderRequest", "proto_rpc_param")
	assertDBEdge(t, edges, "proto:api/node.proto:NodeService.SubmitOrder", model.EdgeUsesType, "proto:api/node.proto:SubmitOrderResponse", "proto_rpc_param")
	// Hop 3 & 4: Go Server -[serves]-> ProtoRPC <-[requests]- TS Client (PascalCase + camelCase + call-site)
	assertDBEdge(t, edges, "go:example.com/xlgrpc4/server:(*NodeServer).QueryBalance", model.EdgeServes, "proto:api/node.proto:NodeService.QueryBalance", "proto_grpc")
	assertDBEdge(t, edges, "go:example.com/xlgrpc4/server:(*NodeServer).SubmitOrder", model.EdgeServes, "proto:api/node.proto:NodeService.SubmitOrder", "proto_grpc")
	assertDBEdge(t, edges, "ts:web/src/api/nodeClient.ts:NodeGrpcClient.QueryBalance", model.EdgeRequests, "proto:api/node.proto:NodeService.QueryBalance", "proto_grpc")
	assertDBEdge(t, edges, "ts:web/src/api/nodeClient.ts:NodeGrpcClient.submitOrder", model.EdgeRequests, "proto:api/node.proto:NodeService.SubmitOrder", "proto_grpc")
	assertDBEdge(t, edges, "ts:web/src/api/nodeClient.ts:runCheckout", model.EdgeRequests, "proto:api/node.proto:NodeService.SubmitOrder", "proto_grpc")

	// Also verify UnresolvedRef PascalCase & camelCase client calls in ProtoGRPCLinker directly.
	rpcSymID := "proto:api/node.proto:NodeService.SubmitOrder"
	callerPascal := "ts:web/src/pages/OrderPage.ts:placeOrderPascal"
	callerCamel := "ts:web/src/pages/OrderPage.ts:placeOrderCamel"
	linked, err := linkers.NewProtoGRPCLinker().Link(ctx, []spi.SemanticUnit{
		{
			Language: identity.LangProto,
			Symbols: []model.Symbol{
				{
					SymbolID:      rpcSymID,
					Language:      identity.LangProto,
					Kind:          "callable",
					LangKind:      "ProtoRPC",
					Name:          "SubmitOrder",
					SimpleName:    "SubmitOrder",
					QualifiedName: "NodeService.SubmitOrder",
					FilePath:      "api/node.proto",
					Layer:         model.LayerProduction,
				},
			},
		},
		{
			Language: identity.LangTS,
			Symbols: []model.Symbol{
				{
					SymbolID:      callerPascal,
					Language:      identity.LangTS,
					Kind:          "callable",
					Name:          "placeOrderPascal",
					SimpleName:    "placeOrderPascal",
					QualifiedName: "placeOrderPascal",
					FilePath:      "web/src/pages/OrderPage.ts",
					Layer:         model.LayerProduction,
				},
				{
					SymbolID:      callerCamel,
					Language:      identity.LangTS,
					Kind:          "callable",
					Name:          "placeOrderCamel",
					SimpleName:    "placeOrderCamel",
					QualifiedName: "placeOrderCamel",
					FilePath:      "web/src/pages/OrderPage.ts",
					Layer:         model.LayerProduction,
				},
			},
			UnresolvedRefs: []spi.UnresolvedRefSpec{
				{SrcSymbolID: callerPascal, Line: 10, WrittenTarget: "client.SubmitOrder"},
				{SrcSymbolID: callerCamel, Line: 20, WrittenTarget: "this.service.submitOrder"},
			},
		},
	})
	if err != nil {
		t.Fatalf("ProtoGRPCLinker.Link: %v", err)
	}
	hasLinked := func(src string, kind model.EdgeKindID, dst string) bool {
		srcPK, dstPK := identity.SymPK(src), identity.SymPK(dst)
		for _, e := range linked {
			if e.SrcPK == srcPK && e.KindID == kind && e.DstPK == dstPK {
				return true
			}
		}
		return false
	}
	if !hasLinked(callerPascal, model.EdgeRequests, rpcSymID) {
		t.Fatalf("missing EdgeRequests for PascalCase client.SubmitOrder: %+v", linked)
	}
	if !hasLinked(callerCamel, model.EdgeRequests, rpcSymID) {
		t.Fatalf("missing EdgeRequests for camelCase this.service.submitOrder: %+v", linked)
	}
}

func TestSolidityABILinker_EndToEndOrchestrator(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeLinkerFile(t, filepath.Join(root, "go.mod"), "module example.com/xlsol\n\ngo 1.24\n")
	writeLinkerFile(t, filepath.Join(root, "contracts/Vault.sol"), `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

contract Vault {
    error InsufficientBalance(uint256 have, uint256 want);
    event Deposit(address indexed user, uint256 amount);

    function deposit(uint256 amount) external {
        if (amount == 0) {
            revert InsufficientBalance(0, 1);
        }
        emit Deposit(msg.sender, amount);
    }
}
`)
	writeLinkerFile(t, filepath.Join(root, "govbind/vault_abigen.go"), `package govbind

type VaultTransactor struct{}

func (v *VaultTransactor) Deposit(amount uint64) error {
	return nil
}
`)
	writeLinkerFile(t, filepath.Join(root, "frontend/src/vault.ts"), `export class VaultClient {
  async deposit(amount: bigint): Promise<void> {
    return;
  }
}
`)

	goScope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("go Extract: %v", err)
	}
	scope := goScope
	scope.Files = append(scope.Files,
		spi.ScopedFile{
			Path:     "contracts/Vault.sol",
			AbsPath:  filepath.Join(root, "contracts/Vault.sol"),
			Language: identity.LangSol,
			Layer:    model.LayerProduction,
		},
		spi.ScopedFile{
			Path:     "frontend/src/vault.ts",
			AbsPath:  filepath.Join(root, "frontend/src/vault.ts"),
			Language: identity.LangTS,
			Layer:    model.LayerProduction,
		},
	)

	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())
	ts := tsfe.NewFrontend()
	defer func() { _ = ts.Close() }()
	reg.RegisterFrontend(ts)
	reg.RegisterFrontend(linkers.NewSolidityFrontend())
	reg.RegisterLinker(linkers.NewSolidityABILinker())

	store := openMigratedStore(t, "sol_abi.db")
	defer func() { _ = store.Close() }()

	orch := merge.NewOrchestrator(store, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold(Sol+Go+TS): %v", err)
	}
	t.Logf("Sol+Go+TS BuildCold: viewGen=%d symbols=%d edges=%d", rep.ViewGen, rep.SymbolsWritten, rep.EdgesWritten)

	edges := queryDBEdges(t, store, rep.ViewGen)
	assertDBEdge(t, edges, "sol:contracts/Vault.sol:Vault.deposit#(uint256)", model.EdgeRevertsWith, "sol:contracts/Vault.sol:Vault.InsufficientBalance", "")
	assertDBEdge(t, edges, "sol:contracts/Vault.sol:Vault", model.EdgeBindsTo, "ts:frontend/src/vault.ts:VaultClient", "sol_abi")
	assertDBEdge(t, edges, "ts:frontend/src/vault.ts:VaultClient.deposit", model.EdgeCalls, "sol:contracts/Vault.sol:Vault.deposit#(uint256)", "sol_abi")
	assertDBEdge(t, edges, "go:example.com/xlsol/govbind:(*VaultTransactor).Deposit", model.EdgeBindsTo, "sol:contracts/Vault.sol:Vault.deposit#(uint256)", "sol_abi")
	assertDBEdge(t, edges, "go:example.com/xlsol/govbind:(*VaultTransactor).Deposit", model.EdgeCalls, "sol:contracts/Vault.sol:Vault.deposit#(uint256)", "sol_abi")
}

func TestCGoFFILinker_EndToEndOrchestratorAndDirect(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeLinkerFile(t, filepath.Join(root, "go.mod"), "module example.com/xlcgo\n\ngo 1.24\n")
	writeLinkerFile(t, filepath.Join(root, "crypto/secp256k1_c.h"), `int secp256k1_ecdsa_recover(int ctx, int sig);
`)
	writeLinkerFile(t, filepath.Join(root, "crypto/secp256k1_c.c"), `#include "secp256k1_c.h"
int secp256k1_ecdsa_recover(int ctx, int sig) {
    return ctx + sig;
}
`)
	writeLinkerFile(t, filepath.Join(root, "crypto/secp256k1_go.go"), `package crypto

/*
#include "secp256k1_c.h"
*/
import "C"

func RecoverPubkey(ctx, sig int) int {
	return int(C.secp256k1_ecdsa_recover(C.int(ctx), C.int(sig)))
}
`)

	// 1. Direct CGo AST + SemanticUnit linking test (GT-XL-03).
	cgoCalls, err := linkers.ExtractCGoCallsFromSource([]byte(`package crypto
import "C"
func RecoverPubkey(ctx, sig int) int { return int(C.secp256k1_ecdsa_recover(C.int(ctx), C.int(sig))) }
`))
	if err != nil || len(cgoCalls) != 1 || cgoCalls[0].CFuncName != "secp256k1_ecdsa_recover" {
		t.Fatalf("ExtractCGoCallsFromSource = %+v (%v), want secp256k1_ecdsa_recover", cgoCalls, err)
	}

	// 2. End-to-end Orchestrator test with real Go + C frontends + CGoFFILinker!
	goScope, err := goscope.NewExtractor().Extract(ctx, root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "1"},
	})
	if err != nil {
		t.Fatalf("go Extract: %v", err)
	}
	scope := goScope
	scope.Files = append(scope.Files,
		spi.ScopedFile{
			Path:     "crypto/secp256k1_c.h",
			AbsPath:  filepath.Join(root, "crypto/secp256k1_c.h"),
			Language: identity.LangC,
			Layer:    model.LayerProduction,
		},
		spi.ScopedFile{
			Path:     "crypto/secp256k1_c.c",
			AbsPath:  filepath.Join(root, "crypto/secp256k1_c.c"),
			Language: identity.LangC,
			Layer:    model.LayerProduction,
		},
	)

	reg := spi.NewRegistry()
	reg.RegisterFrontend(gofe.NewFrontend())
	cfe := ccfe.NewCFrontend(ccfe.WithEnableLSP(false))
	defer func() { _ = cfe.Close() }()
	reg.RegisterFrontend(cfe)
	reg.RegisterLinker(linkers.NewCGoFFILinker(linkers.WithCGoWorkspaceRoot(root)))

	store := openMigratedStore(t, "cgo_ffi.db")
	defer func() { _ = store.Close() }()

	orch := merge.NewOrchestrator(store, reg)
	rep, err := orch.BuildCold(ctx, scope)
	if err != nil {
		t.Fatalf("BuildCold(Go+C CGo): %v", err)
	}
	t.Logf("Go+C CGo BuildCold: viewGen=%d symbols=%d edges=%d", rep.ViewGen, rep.SymbolsWritten, rep.EdgesWritten)

	edges := queryDBEdges(t, store, rep.ViewGen)
	assertDBEdge(t, edges, "go:example.com/xlcgo/crypto:RecoverPubkey", model.EdgeLinksTo, "c:extern:secp256k1_ecdsa_recover", "cgo_ffi")
	assertDBEdge(t, edges, "go:example.com/xlcgo/crypto:RecoverPubkey", model.EdgeCalls, "c:extern:secp256k1_ecdsa_recover", "cgo_ffi")
}

type dbEdgeRow struct {
	srcID    string
	kindID   model.EdgeKindID
	dstID    string
	dispatch string
}

func queryDBEdges(t *testing.T, store *sqlite.Store, viewGen int64) []dbEdgeRow {
	t.Helper()
	rows, err := store.DB().Query(`
		SELECT s1.symbol_id, e.kind_id, s2.symbol_id, e.dispatch_kind
		FROM edges e
		JOIN symbols s1 ON s1.sym_pk = e.src_pk
		JOIN symbols s2 ON s2.sym_pk = e.dst_pk
		WHERE e.view_gen = ?
	`, viewGen)
	if err != nil {
		t.Fatalf("query edges: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var out []dbEdgeRow
	for rows.Next() {
		var r dbEdgeRow
		var k int
		if err := rows.Scan(&r.srcID, &k, &r.dstID, &r.dispatch); err != nil {
			t.Fatalf("scan edge: %v", err)
		}
		r.kindID = model.EdgeKindID(k)
		out = append(out, r)
	}
	return out
}

func assertDBEdge(t *testing.T, edges []dbEdgeRow, srcID string, kind model.EdgeKindID, dstID, dispatch string) {
	t.Helper()
	for _, e := range edges {
		if e.srcID == srcID && e.kindID == kind && e.dstID == dstID {
			if dispatch == "" || e.dispatch == dispatch {
				return
			}
		}
	}
	t.Fatalf("missing DB edge (%s -[%s/%s]-> %s); got=%+v", srcID, kind.String(), dispatch, dstID, edges)
}

func openMigratedStore(t *testing.T, name string) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("open store %s: %v", name, err)
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		t.Fatalf("migrate store %s: %v", name, err)
	}
	return store
}

func writeLinkerFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
