package all_test

import (
	"testing"

	frontendall "github.com/0xmhha/knowledge-system/pkg/frontend/all"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestRegisterAllFrontendsAndLinkers(t *testing.T) {
	if _, err := frontendall.RegisterAll(nil, frontendall.Options{}); err == nil {
		t.Fatal("expected error for nil registry")
	}

	reg := spi.NewRegistry()
	pool, err := frontendall.RegisterAll(reg, frontendall.Options{
		WorkspaceRoot: t.TempDir(),
		EnableLSP:     false,
	})
	if err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if pool == nil {
		t.Fatal("expected non-nil ToolchainPool")
	}

	for _, lang := range []string{"go", "ts", "js", "py", "rs", "java", "c", "cpp", "proto", "sol"} {
		if _, ok := reg.Frontend(lang); !ok {
			t.Fatalf("missing frontend for %q", lang)
		}
	}
	for _, lang := range []string{"go", "ts", "js", "py", "rs", "java", "c", "cpp"} {
		if _, ok := reg.Verifier(lang); !ok {
			t.Fatalf("missing verifier for %q", lang)
		}
	}
	if len(reg.Linkers()) != 3 {
		t.Fatalf("expected 3 linkers, got %d", len(reg.Linkers()))
	}

	if err := reg.Close(); err != nil {
		t.Fatalf("reg.Close: %v", err)
	}
}
