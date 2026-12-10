package scipbridge

import (
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/spi"
)

func TestShimReexports(t *testing.T) {
	raw := EncodeIndex(Index{
		Metadata: Metadata{Version: 1},
	})
	idx, err := DecodeIndex(raw)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	if idx.Metadata.Version != 1 {
		t.Fatalf("Version = %d, want 1", idx.Metadata.Version)
	}
	unit, err := ImportSCIP(raw, spi.BuildScope{ConfigID: "shim"})
	if err != nil {
		t.Fatalf("ImportSCIP: %v", err)
	}
	if unit.ConfigID != "shim" {
		t.Fatalf("ConfigID = %q, want shim", unit.ConfigID)
	}
}
