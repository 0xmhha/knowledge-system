package linkers

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

func TestFrontendLinkers_RejectSymlinksAndOversizedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretGo := filepath.Join(outside, "secret.go")
	if err := os.WriteFile(secretGo, []byte("package main\n/* secret_token_do_not_leak */\nimport \"C\"\nfunc f() { C.leak() }\n"), 0o644); err != nil {
		t.Fatalf("write secret.go: %v", err)
	}

	repo := t.TempDir()
	if err := os.Symlink(secretGo, filepath.Join(repo, "leak.go")); err != nil {
		t.Fatalf("symlink leak.go: %v", err)
	}

	linker := NewCGoFFILinker(WithCGoWorkspaceRoot(repo))
	if got := linker.readGoFile("leak.go"); got != nil {
		t.Fatalf("CGoFFILinker.readGoFile followed symlink: %q", got)
	}
	if got := linker.readGoFile("../outside/secret.go"); got != nil {
		t.Fatalf("CGoFFILinker.readGoFile traversed outside root: %q", got)
	}

	if _, err := readLinkerScopedContent(repo, spi.ScopedFile{Path: "leak.go", AbsPath: filepath.Join(repo, "leak.go")}); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
		t.Fatalf("readLinkerScopedContent(symlink): err=%v, want ErrSymlinkOrNonRegular", err)
	}

	giantBuf := bytes.Repeat([]byte("// proto padding\n"), int((safefs.DefaultMaxSourceFileBytes+64)/17)+1)
	if err := os.WriteFile(filepath.Join(repo, "giant.proto"), giantBuf, 0o644); err != nil {
		t.Fatalf("write giant.proto: %v", err)
	}
	if _, err := readLinkerScopedContent(repo, spi.ScopedFile{Path: "giant.proto", AbsPath: filepath.Join(repo, "giant.proto")}); !errors.Is(err, safefs.ErrFileTooLarge) {
		t.Fatalf("readLinkerScopedContent(oversized): err=%v, want ErrFileTooLarge", err)
	}
}
