package spi

import (
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/model"
)

func TestScopePolicy_LinkedOnlyAndExcludePatterns(t *testing.T) {
	scope := BuildScope{
		Root:        "/repo",
		BuildSystem: "go",
		Files: []ScopedFile{
			{Path: "pkg/a/a.go", Layer: model.LayerProduction},
			{Path: "pkg/a/a_test.go", Layer: model.LayerTest},
			{Path: "pkg/a/types.pb.go", Layer: model.LayerGenerated},
			{Path: "vendor/dep/d.go", Layer: model.LayerOutside},
			{Path: "testdata/fixture.go", Layer: model.LayerProduction},
		},
		Inclusions: []ExplicitInclude{
			{Path: "proto/service.proto", Language: "proto"},
			{Path: "vendor/proto/ext.proto", Language: "proto"},
		},
	}

	// Nil ScopePolicyFunc is a no-op.
	var nilFn ScopePolicyFunc
	unchanged := nilFn.Filter(scope)
	if len(unchanged.Files) != len(scope.Files) {
		t.Fatalf("nil ScopePolicyFunc altered file count: %d != %d", len(unchanged.Files), len(scope.Files))
	}

	linked := LinkedOnlyPolicy.Filter(scope)
	if len(linked.Files) != 4 {
		t.Fatalf("LinkedOnlyPolicy kept %d files, want 4", len(linked.Files))
	}
	for _, f := range linked.Files {
		if f.Layer == model.LayerOutside {
			t.Fatalf("LinkedOnlyPolicy retained outside file: %+v", f)
		}
	}

	// Original slice must not be mutated.
	if len(scope.Files) != 5 {
		t.Fatalf("LinkedOnlyPolicy mutated original scope.Files")
	}

	excl := ExcludePatternsPolicy("*.pb.go", "vendor/**", "**/fixture.go")
	filtered := excl.Filter(linked)
	if len(filtered.Files) != 2 {
		t.Fatalf("ExcludePatternsPolicy kept %d files (%+v), want 2", len(filtered.Files), filtered.Files)
	}
	if filtered.Files[0].Path != "pkg/a/a.go" || filtered.Files[1].Path != "pkg/a/a_test.go" {
		t.Fatalf("unexpected remaining files: %+v", filtered.Files)
	}
	if len(filtered.Inclusions) != 1 || filtered.Inclusions[0].Path != "proto/service.proto" {
		t.Fatalf("unexpected remaining inclusions: %+v", filtered.Inclusions)
	}
}
