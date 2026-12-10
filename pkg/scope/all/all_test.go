package all_test

import (
	"testing"

	scopeall "github.com/0xmhha/knowledge-system/pkg/scope/all"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestRegisterAllScopeExtractors(t *testing.T) {
	reg := spi.NewRegistry()
	defer func() { _ = reg.Close() }()

	// Nil registry must be a safe no-op.
	scopeall.RegisterAll(nil)

	extractors := scopeall.Extractors()
	if len(extractors) != 6 {
		t.Fatalf("Extractors() count = %d, want 6", len(extractors))
	}

	scopeall.RegisterAll(reg)
	for _, bs := range []string{"go", "tsc", "python", "cargo", "gradle", "cmake"} {
		if _, ok := reg.ScopeExtractor(bs); !ok {
			t.Fatalf("missing registered ScopeExtractor for %q", bs)
		}
	}
}
