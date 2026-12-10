package java_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/merge"
	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/core/spi"
	"github.com/0xmhha/knowledge-system/internal/core/verify"
	javafe "github.com/0xmhha/knowledge-system/internal/frontends/java"
	javascope "github.com/0xmhha/knowledge-system/internal/scope/java"
	"github.com/0xmhha/knowledge-system/internal/storage/sqlite"
)

func createJavaFixtureRepo(t *testing.T, root string) {
	t.Helper()
	writeJvFile(t, filepath.Join(root, "build.gradle.kts"), `dependencies {
    implementation("org.springframework.boot:spring-boot-starter:3.2.0")
}
`)
	writeJvFile(t, filepath.Join(root, "src/main/java/com/acme/pay/PaymentGateway.java"), `package com.acme.pay;

public interface PaymentGateway {
    boolean charge(String account, long cents);
}
`)
	writeJvFile(t, filepath.Join(root, "src/main/java/com/acme/pay/StripeGateway.java"), `package com.acme.pay;

import org.springframework.stereotype.Service;

@Service
public class StripeGateway implements PaymentGateway {
    @Override
    public boolean charge(String account, long cents) {
        return cents > 0 && account != null;
    }
}
`)
	writeJvFile(t, filepath.Join(root, "src/main/java/com/acme/pay/LedgerService.java"), `package com.acme.pay;

import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.stereotype.Service;

@Service
public class LedgerService {
    @Autowired
    private PaymentGateway gateway;

    public boolean transfer(String account, long cents) {
        return gateway.charge(account, cents);
    }

    public boolean transfer(String account) {
        return transfer(account, 100L);
    }
}
`)
	writeJvFile(t, filepath.Join(root, "src/main/java/com/acme/pay/SyncClient.java"), `package com.acme.pay;

import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.util.Map;
import java.util.concurrent.CompletableFuture;

public class SyncClient {
    private final Object lock = new Object();

    public synchronized String badSyncHttp(HttpClient httpClient, HttpRequest req) throws Exception {
        HttpResponse<String> resp = httpClient.send(req, HttpResponse.BodyHandlers.ofString());
        return resp.body();
    }

    public void badSyncBlockSleep(CompletableFuture<String> future) throws Exception {
        synchronized (lock) {
            Thread.sleep(250);
            future.get();
        }
    }

    public String cleanScopedSync(HttpClient httpClient, HttpRequest req, Map<String, String> cache) throws Exception {
        String cached;
        synchronized (lock) {
            cached = cache.get("key");
        }
        if (cached != null) {
            return cached;
        }
        return httpClient.send(req, HttpResponse.BodyHandlers.ofString()).body();
    }
}
`)
	writeJvFile(t, filepath.Join(root, "src/main/java/com/acme/pay/UnsafeRepo.java"), `package com.acme.pay;

import java.io.InputStream;
import java.io.ObjectInputFilter;
import java.io.ObjectInputStream;
import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.Statement;

public class UnsafeRepo {
    public ResultSet badSqlConcat(Connection conn, String userId) throws Exception {
        Statement stmt = conn.createStatement();
        return stmt.executeQuery("SELECT * FROM users WHERE id = '" + userId + "'");
    }

    public Object badDeserialize(InputStream in) throws Exception {
        ObjectInputStream ois = new ObjectInputStream(in);
        return ois.readObject();
    }

    public ResultSet cleanPreparedSql(Connection conn, String userId) throws Exception {
        PreparedStatement ps = conn.prepareStatement("SELECT * FROM users WHERE id = ?");
        ps.setString(1, userId);
        return ps.executeQuery();
    }

    public Object cleanFilteredDeserialize(InputStream in) throws Exception {
        ObjectInputStream ois = new ObjectInputStream(in);
        ois.setObjectInputFilter(ObjectInputFilter.Config.createFilter("com.acme.*;!*"));
        return ois.readObject();
    }
}
`)
}

func TestJavaFrontend_OverloadsDIRulesVerifierAndCompareCold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	createJavaFixtureRepo(t, root)

	ext := javascope.NewExtractor()
	fe := javafe.NewFrontend()
	defer func() { _ = fe.Close() }()
	ver := javafe.NewVerifier()
	defer func() { _ = ver.Close() }()

	scope1, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}

	reg := spi.NewRegistry()
	reg.RegisterScopeExtractor(ext)
	reg.RegisterFrontend(fe)
	reg.RegisterVerifier(ver)

	incStore, err := sqlite.Open(filepath.Join(t.TempDir(), "java_inc.db"))
	if err != nil {
		t.Fatalf("open inc store: %v", err)
	}
	defer func() { _ = incStore.Close() }()
	if err := incStore.Migrate(); err != nil {
		t.Fatalf("migrate inc store: %v", err)
	}

	orch := merge.NewOrchestrator(incStore, reg)
	coldRep, err := orch.BuildCold(ctx, scope1)
	if err != nil {
		t.Fatalf("BuildCold: %v", err)
	}
	if coldRep.SymbolsWritten == 0 || coldRep.EdgesWritten == 0 {
		t.Fatalf("unexpected empty Java cold build: %+v", coldRep)
	}

	semUnit, err := fe.EnrichSemantic(ctx, scope1, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}

	symByID := make(map[string]model.Symbol, len(semUnit.Symbols))
	for _, s := range semUnit.Symbols {
		symByID[s.SymbolID] = s
	}

	// 1. Canonical overloaded method IDs matching identity.Format!
	idTwoArgs := "java:com.acme.pay.LedgerService:transfer#(java.lang.String,long)"
	idOneArg := "java:com.acme.pay.LedgerService:transfer#(java.lang.String)"
	if _, ok := symByID[idTwoArgs]; !ok {
		t.Fatalf("missing overloaded symbol %s", idTwoArgs)
	}
	if _, ok := symByID[idOneArg]; !ok {
		t.Fatalf("missing overloaded symbol %s", idOneArg)
	}

	hasEdge := func(src string, kind model.EdgeKindID, dst string, dispatch string) bool {
		for _, e := range semUnit.Edges {
			if e.SrcSymbolID == src && e.KindID == kind && e.DstSymbolID == dst {
				if dispatch == "" || e.DispatchKind == dispatch {
					return true
				}
			}
		}
		return false
	}

	// 2. @Override + @Service/@Autowired DI dispatch edges!
	if !hasEdge("java:com.acme.pay:StripeGateway", model.EdgeImplements, "java:com.acme.pay:PaymentGateway", "") {
		t.Fatalf("missing EdgeImplements StripeGateway -> PaymentGateway")
	}
	if !hasEdge("java:com.acme.pay.StripeGateway:charge#(java.lang.String,long)", model.EdgeOverrides, "java:com.acme.pay.PaymentGateway:charge#(java.lang.String,long)", "") {
		t.Fatalf("missing EdgeOverrides StripeGateway.charge -> PaymentGateway.charge")
	}
	if !hasEdge("java:com.acme.pay.LedgerService:gateway", model.EdgeDispatchesTo, "java:com.acme.pay:StripeGateway", "di") {
		t.Fatalf("missing field DI EdgeDispatchesTo LedgerService.gateway -> StripeGateway")
	}
	if !hasEdge(idTwoArgs, model.EdgeCalls, "java:com.acme.pay.PaymentGateway:charge#(java.lang.String,long)", "") {
		t.Fatalf("missing interface EdgeCalls transfer -> PaymentGateway.charge")
	}
	if !hasEdge(idTwoArgs, model.EdgeDispatchesTo, "java:com.acme.pay.StripeGateway:charge#(java.lang.String,long)", "di") {
		t.Fatalf("missing DI EdgeDispatchesTo transfer -> StripeGateway.charge")
	}
	// Overload arity resolution: transfer(String) -> transfer(String,long)
	if !hasEdge(idOneArg, model.EdgeCalls, idTwoArgs, "") {
		t.Fatalf("missing overload call transfer#(String) -> transfer#(String,long)")
	}

	// 3. Deterministic rules + 0 FP on clean code!
	var syncFindings, secFindings int
	for _, f := range semUnit.Findings {
		switch f.SymbolQName {
		case "com.acme.pay.SyncClient.cleanScopedSync#(HttpClient,HttpRequest,Map)",
			"com.acme.pay.UnsafeRepo.cleanPreparedSql#(Connection,java.lang.String)",
			"com.acme.pay.UnsafeRepo.cleanFilteredDeserialize#(InputStream)":
			t.Fatalf("false positive finding on clean method %s: %+v", f.SymbolQName, f)
		}
		switch f.RuleID {
		case javafe.RuleSynchronizedBlockingIO:
			syncFindings++
		case javafe.RuleTaintSQLiOrUnsafeDeser:
			secFindings++
		}
	}
	if syncFindings != 3 {
		t.Fatalf("SYNCHRONIZED_BLOCKING_IO count = %d, want 3 (httpClient.send + Thread.sleep + future.get); findings=%+v", syncFindings, semUnit.Findings)
	}
	if secFindings != 2 {
		t.Fatalf("TAINT_SQLI_OR_UNSAFE_DESERIALIZATION count = %d, want 2 (sqli + readObject); findings=%+v", secFindings, semUnit.Findings)
	}

	// 4. Verifier passes with 0 discrepancies.
	verRep, err := verify.VerifyGeneration(ctx, incStore, coldRep.ViewGen, scope1, ver)
	if err != nil {
		t.Fatalf("VerifyGeneration: %v", err)
	}
	if len(verRep.MissingDecls) != 0 || len(verRep.MissingCalls) != 0 || verRep.Misresolved != 0 {
		t.Fatalf("unexpected verify discrepancies: %+v", verRep)
	}

	// 5. Incremental edit to StripeGateway.java -> CompareCold.TotalDiff == 0!
	stripePath := filepath.Join(root, "src/main/java/com/acme/pay/StripeGateway.java")
	origStripe, err := os.ReadFile(stripePath)
	if err != nil {
		t.Fatalf("read StripeGateway.java: %v", err)
	}
	// Insert helper method before final `}`
	editedStripe := string(origStripe[:len(origStripe)-2]) + "\n    public String provider() {\n        return \"stripe\";\n    }\n}\n"
	writeJvFile(t, stripePath, editedStripe)

	scope2, err := ext.Extract(ctx, root, spi.ScopeOptions{})
	if err != nil {
		t.Fatalf("Extract after edit: %v", err)
	}
	incRep, err := orch.BuildIncremental(ctx, scope2, coldRep.ViewGen)
	if err != nil {
		t.Fatalf("BuildIncremental: %v", err)
	}
	if incRep.Route != "incremental" {
		t.Fatalf("expected Route=incremental, got %q", incRep.Route)
	}

	freshStore, err := sqlite.Open(filepath.Join(t.TempDir(), "java_fresh.db"))
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	defer func() { _ = freshStore.Close() }()
	if err := freshStore.Migrate(); err != nil {
		t.Fatalf("migrate fresh store: %v", err)
	}
	freshOrch := merge.NewOrchestrator(freshStore, reg)
	freshRep, err := freshOrch.BuildCold(ctx, scope2)
	if err != nil {
		t.Fatalf("fresh BuildCold: %v", err)
	}

	diff, err := verify.CompareCold(incStore, incRep.ViewGen, freshStore, freshRep.ViewGen)
	if err != nil {
		t.Fatalf("CompareCold: %v", err)
	}
	t.Logf("Java CompareCold: TotalDiff=%d (missingSyms=%d extraSyms=%d missingEdges=%d extraEdges=%d)",
		diff.TotalDiff, len(diff.MissingSymbols), len(diff.ExtraSymbols), len(diff.MissingEdges), len(diff.ExtraEdges))
	if diff.TotalDiff != 0 {
		t.Fatalf("CompareCold diff != 0: %+v", diff)
	}

	// 6. OnDemandAnalyzer check.
	snippet := []byte(`public synchronized void fetchRemote(HttpClient httpClient, HttpRequest req) throws Exception {
    httpClient.send(req, null);
}
`)
	c, err := fe.BuildCFG(snippet, 15)
	if err != nil {
		t.Fatalf("BuildCFG: %v", err)
	}
	du, err := fe.ReachingDefs(c)
	if err != nil || du == nil {
		t.Fatalf("ReachingDefs: %v", err)
	}
	onDemFindings, err := fe.AnalyzeSafetyLiveness(ctx, spi.SymbolRef{FilePath: "src/main/java/Snippet.java", StartLine: 15}, snippet, nil)
	if err != nil {
		t.Fatalf("AnalyzeSafetyLiveness: %v", err)
	}
	if len(onDemFindings) != 1 || onDemFindings[0].RuleID != javafe.RuleSynchronizedBlockingIO {
		t.Fatalf("expected 1 OnDemandAnalyzer finding, got %+v", onDemFindings)
	}
	if onDemFindings[0].FileLine != 16 {
		t.Fatalf("expected shifted FileLine=16, got %d", onDemFindings[0].FileLine)
	}
}

func writeJvFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
