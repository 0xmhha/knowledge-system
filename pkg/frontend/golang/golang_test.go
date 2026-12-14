package golang

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
	goscope "github.com/0xmhha/knowledge-system/pkg/scope/golang"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func createTestModule(t *testing.T) (string, spi.BuildScope) {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	writeFile("go.mod", "module example.com/pkgtest\n\ngo 1.25\n")
	writeFile("pkg/greeter/greeter.go", `package greeter

type Greeter interface {
	Greet(name string) string
}

type EnglishGreeter struct {
	Prefix string
}

func (g *EnglishGreeter) Greet(name string) string {
	return g.Prefix + name
}

type UnusedGreeter struct{}

func (u *UnusedGreeter) Greet(name string) string {
	return "unused:" + name
}

func NewEnglish(prefix string) *EnglishGreeter {
	return &EnglishGreeter{Prefix: prefix}
}
`)
	writeFile("pkg/greeter/extra.go", `package greeter

func init() {}
`)
	writeFile("cmd/app/main.go", `package main

import (
	"fmt"
	"example.com/pkgtest/pkg/greeter"
)

func init() {}

func Run(g greeter.Greeter, who string) string {
	defer func() {}()
	if who == "" {
		return "anon"
	}
	return g.Greet(who)
}

func main() {
	g := greeter.NewEnglish("hi ")
	fmt.Println(Run(g, "world"))
}
`)

	scope, err := goscope.NewExtractor().Extract(context.Background(), root, spi.ScopeOptions{
		Env: map[string]string{"CGO_ENABLED": "0"},
	})
	if err != nil {
		t.Fatalf("Extract scope: %v", err)
	}
	return root, scope
}

func TestFrontend_ExtractFast(t *testing.T) {
	ctx := context.Background()
	_, scope := createTestModule(t)

	var fe spi.LanguageFrontend = NewFrontend()
	if fe.Language() != "go" {
		t.Fatalf("Language() = %q, want go", fe.Language())
	}
	exts := fe.Extensions()
	if len(exts) != 1 || exts[0] != ".go" {
		t.Fatalf("Extensions() = %v, want [.go]", exts)
	}

	var (
		totalSyms  int
		totalFacts int
		initIDs    []string
		foundGreet bool
	)
	for _, sf := range scope.Files {
		src, err := os.ReadFile(sf.AbsPath)
		if err != nil {
			t.Fatalf("read %s: %v", sf.AbsPath, err)
		}
		fu, err := fe.ExtractFast(ctx, sf, src)
		if err != nil {
			t.Fatalf("ExtractFast(%s): %v", sf.Path, err)
		}
		totalSyms += len(fu.Symbols)
		totalFacts += len(fu.StmtFacts)
		for _, sym := range fu.Symbols {
			if sym.Name == "init" {
				initIDs = append(initIDs, sym.SymbolID)
			}
			if strings.Contains(sym.SymbolID, "(*EnglishGreeter).Greet") {
				foundGreet = true
			}
		}
	}

	if totalSyms == 0 || totalFacts == 0 {
		t.Fatalf("expected non-zero symbols (%d) and stmt facts (%d)", totalSyms, totalFacts)
	}
	if !foundGreet {
		t.Fatalf("expected (*EnglishGreeter).Greet symbol in ExtractFast output")
	}
	if len(initIDs) != 2 || initIDs[0] == initIDs[1] {
		t.Fatalf("expected 2 distinct disambiguated init() IDs, got %v", initIDs)
	}
}

func TestFrontend_EnrichSemantic_Dependencies_And_Verifier(t *testing.T) {
	ctx := context.Background()
	_, scope := createTestModule(t)

	fe := NewFrontend()
	unit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		t.Fatalf("EnrichSemantic: %v", err)
	}
	if unit.Language != "go" {
		t.Fatalf("unit.Language = %q, want go", unit.Language)
	}
	if len(unit.Symbols) == 0 || len(unit.Edges) == 0 {
		t.Fatalf("expected symbols (%d) and edges (%d)", len(unit.Symbols), len(unit.Edges))
	}

	// Verify Run -> (*EnglishGreeter).Greet call edge (resolved via VTA/interface dispatch)
	// and main -> NewEnglish static call edge.
	symSet := make(map[string]bool, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symSet[s.SymbolID] = true
	}
	edgeSet := make(map[string]bool, len(unit.Edges))
	var hasNewEnglishCall, hasInvokeGreet, hasVTADispatch, hasUnusedVTA, hasImplements bool
	for _, e := range unit.Edges {
		edgeSet[e.SrcSymbolID+"|"+e.DstSymbolID] = true
		if strings.Contains(e.SrcSymbolID, ":main") && strings.Contains(e.DstSymbolID, ":NewEnglish") && e.KindID == model.EdgeCalls {
			hasNewEnglishCall = true
		}
		if strings.Contains(e.SrcSymbolID, ":Run") && strings.Contains(e.DstSymbolID, ":Greeter.Greet") && e.KindID == model.EdgeInvokes {
			hasInvokeGreet = true
		}
		if e.KindID == model.EdgeDispatchesTo && e.DispatchKind == "vta" && strings.Contains(e.SrcSymbolID, ":Greeter.Greet") {
			if strings.Contains(e.DstSymbolID, "(*EnglishGreeter).Greet") && e.Provenance == spi.TierStaticFlow {
				hasVTADispatch = true
			}
			if strings.Contains(e.DstSymbolID, "(*UnusedGreeter).Greet") {
				hasUnusedVTA = true
			}
		}
		if strings.Contains(e.SrcSymbolID, "EnglishGreeter") && strings.Contains(e.DstSymbolID, "Greeter") && e.KindID == model.EdgeImplements {
			hasImplements = true
		}
	}
	if !hasNewEnglishCall {
		t.Fatalf("expected static call edge main -> NewEnglish")
	}
	if !hasInvokeGreet {
		t.Fatalf("expected interface invoke edge Run -> Greeter.Greet")
	}
	if !hasVTADispatch {
		t.Fatalf("expected VTA dispatch edge Greeter.Greet -> (*EnglishGreeter).Greet (TierStaticFlow)")
	}
	if hasUnusedVTA {
		t.Fatalf("UnusedGreeter.Greet must NOT have VTA dispatch edge")
	}
	if !hasImplements {
		t.Fatalf("expected implements edge EnglishGreeter -> Greeter")
	}

	// Check Dependencies: cmd/app/main.go should depend on pkg/greeter files.
	deps, err := fe.Dependencies(ctx, scope)
	if err != nil {
		t.Fatalf("Dependencies: %v", err)
	}
	mainDeps := deps["cmd/app/main.go"]
	if len(mainDeps) == 0 {
		t.Fatalf("expected dependencies for cmd/app/main.go, got none (all=%v)", deps)
	}
	foundGreeterDep := false
	for _, d := range mainDeps {
		if d == "pkg/greeter/greeter.go" {
			foundGreeterDep = true
			break
		}
	}
	if !foundGreeterDep {
		t.Fatalf("expected cmd/app/main.go to depend on pkg/greeter/greeter.go, got %v", mainDeps)
	}

	// Check Verifier: every TruthFactDecl and TruthFactStaticCall must be recalled by EnrichSemantic.
	var v spi.LanguageVerifier = NewVerifier()
	if v.Language() != "go" {
		t.Fatalf("Verifier.Language() = %q, want go", v.Language())
	}
	seq, err := v.ComputeTruth(ctx, scope)
	if err != nil {
		t.Fatalf("Verifier.ComputeTruth: %v", err)
	}

	var declCount, callCount int
	for tf := range seq {
		switch tf.Kind {
		case spi.TruthFactDecl:
			declCount++
			if !symSet[tf.SymbolID] {
				t.Fatalf("missed declaration truth fact: %s (%s:%d)", tf.SymbolID, tf.FilePath, tf.Line)
			}
		case spi.TruthFactStaticCall:
			callCount++
			if !edgeSet[tf.SymbolID+"|"+tf.TargetID] {
				t.Fatalf("missed static call truth fact: %s -> %s (%s:%d)", tf.SymbolID, tf.TargetID, tf.FilePath, tf.Line)
			}
		}
	}
	if declCount == 0 || callCount == 0 {
		t.Fatalf("expected non-zero truth facts, got decls=%d calls=%d", declCount, callCount)
	}
}

func TestWithPkgAttr(t *testing.T) {
	if got := WithPkgAttr("", ""); got != "" {
		t.Fatalf("empty pkgName gave %q, want empty", got)
	}
	if got := WithPkgAttr("", "main"); got != `{"pkg":"main"}` {
		t.Fatalf("WithPkgAttr(\"\", \"main\") = %q, want {\"pkg\":\"main\"}", got)
	}
	merged := WithPkgAttr(`{"role":"entry"}`, "custompkg")
	var m map[string]any
	if err := json.Unmarshal([]byte(merged), &m); err != nil {
		t.Fatalf("unmarshal merged %q: %v", merged, err)
	}
	if m["role"] != "entry" || m["pkg"] != "custompkg" {
		t.Fatalf("merged attrs = %v, want role=entry and pkg=custompkg", m)
	}
}

func TestBuildEnvSlice_SanitizationAndIsolation(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "super-secret-host-key")
	t.Setenv("GOFLAGS", "-toolexec=/tmp/evil")
	t.Setenv("GOWORK", "/tmp/evil.work")
	t.Setenv("GOPROXY", "https://evil.example")
	t.Setenv("GOTOOLCHAIN", "auto")
	t.Setenv("GOENV", "/tmp/evil-goenv")
	t.Setenv("GIT_CONFIG_COUNT", "0")

	env := buildEnvSlice(map[string]string{
		"CGO_ENABLED":           "1",
		"AWS_SECRET_ACCESS_KEY": "override-secret-attempt",
		"GOFLAGS":               "-toolexec=/tmp/override-evil",
		"GOWORK":                "/tmp/override-evil.work",
		"GIT_CONFIG_COUNT":      "0",
	})

	kv := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			kv[k] = v
		}
	}

	if _, leaked := kv["AWS_SECRET_ACCESS_KEY"]; leaked {
		t.Fatalf("AWS_SECRET_ACCESS_KEY leaked into sanitized env")
	}
	if kv["GOFLAGS"] != "" {
		t.Fatalf("GOFLAGS = %q, want empty", kv["GOFLAGS"])
	}
	if kv["GOWORK"] != "off" {
		t.Fatalf("GOWORK = %q, want off", kv["GOWORK"])
	}
	if kv["GOPROXY"] != "off" {
		t.Fatalf("GOPROXY = %q, want off even when host GOPROXY is set", kv["GOPROXY"])
	}
	if kv["GOTOOLCHAIN"] != "local" {
		t.Fatalf("GOTOOLCHAIN = %q, want local even when host GOTOOLCHAIN is set", kv["GOTOOLCHAIN"])
	}
	if kv["GOENV"] != "off" {
		t.Fatalf("GOENV = %q, want off even when host GOENV is set", kv["GOENV"])
	}
	if kv["CGO_ENABLED"] != "1" {
		t.Fatalf("CGO_ENABLED = %q, want 1", kv["CGO_ENABLED"])
	}
	for key, want := range execguard.GitIsolatedEnv() {
		if got, ok := kv[key]; !ok || got != want {
			t.Fatalf("Git isolation %s = %q (set=%v), want %q", key, got, ok, want)
		}
	}

	overrideEnv := buildEnvSlice(map[string]string{"GOPROXY": "file:///local/cache"})
	overrideKV := make(map[string]string, len(overrideEnv))
	for _, entry := range overrideEnv {
		if k, v, ok := strings.Cut(entry, "="); ok {
			overrideKV[k] = v
		}
	}
	if overrideKV["GOPROXY"] != "file:///local/cache" {
		t.Fatalf("explicit GOPROXY override = %q, want file:///local/cache", overrideKV["GOPROXY"])
	}
	if !hasBuildVCSFlag([]string{"-tags=foo", "-buildvcs=false"}) {
		t.Fatalf("hasBuildVCSFlag failed to detect -buildvcs=false")
	}
	if hasBuildVCSFlag([]string{"-tags=foo"}) {
		t.Fatalf("hasBuildVCSFlag falsely detected -buildvcs")
	}
}
