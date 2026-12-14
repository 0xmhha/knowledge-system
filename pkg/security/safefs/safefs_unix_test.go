//go:build unix

package safefs_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
)

func TestReadRegularFile_RejectsFIFO(t *testing.T) {
	root := t.TempDir()
	fifoPath := filepath.Join(root, "pipe.go")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	if _, err := safefs.ReadRegularFileUnderRoot(root, "pipe.go", 1024); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
		t.Fatalf("ReadRegularFileUnderRoot(fifo): err=%v, want ErrSymlinkOrNonRegular", err)
	}
	if _, err := safefs.ReadRegularFileBounded(fifoPath, 1024); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
		t.Fatalf("ReadRegularFileBounded(fifo): err=%v, want ErrSymlinkOrNonRegular", err)
	}

	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ReadDir: len=%d err=%v", len(entries), err)
	}
	if safefs.IsRegularDirEntry(entries[0]) {
		t.Fatal("IsRegularDirEntry(fifo) = true, want false")
	}
}
