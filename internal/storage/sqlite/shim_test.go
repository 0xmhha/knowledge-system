package sqlite

import (
	"path/filepath"
	"testing"
)

func TestShim_OpenMigrateAndBlobRoundTrip(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "shim.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	raw := []byte("alpha\nbeta\ngamma\n")
	enc, err := CompressBlob(raw)
	if err != nil {
		t.Fatalf("CompressBlob: %v", err)
	}
	dec, err := DecompressBlob(enc)
	if err != nil {
		t.Fatalf("DecompressBlob: %v", err)
	}
	if string(dec) != string(raw) {
		t.Fatalf("DecompressBlob = %q, want %q", string(dec), string(raw))
	}
	offsets := DecodeLineOffsets(EncodeLineOffsets(raw))
	if got := SliceLines(raw, offsets, 2, 2); got != "beta" {
		t.Fatalf("SliceLines(2,2) = %q, want %q", got, "beta")
	}
}
