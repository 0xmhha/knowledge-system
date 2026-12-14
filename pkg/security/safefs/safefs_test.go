package safefs_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
)

func writeTestFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestReadRegularFileUnderRoot_ValidAndMacOSSymlinkRoot(t *testing.T) {
	root := t.TempDir()
	want := []byte("package main\nfunc main() {}\n")
	writeTestFile(t, filepath.Join(root, "sub", "main.go"), want)

	// 1. Relative path under root.
	got, err := safefs.ReadRegularFileUnderRoot(root, "sub/main.go", safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		t.Fatalf("ReadRegularFileUnderRoot(rel): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// 2. Absolute path under unresolved root.
	absTarget := filepath.Join(root, "sub", "main.go")
	got, err = safefs.ReadRegularFileUnderRoot(root, absTarget, 0)
	if err != nil {
		t.Fatalf("ReadRegularFileUnderRoot(abs): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// 3. Cross-canonicalization (macOS /var vs /private/var):
	// resolvedRoot + unresolved absTarget AND unresolved root + resolved absTarget.
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks(root): %v", err)
	}
	resolvedTarget := filepath.Join(resolvedRoot, "sub", "main.go")

	got, err = safefs.ReadRegularFileUnderRoot(resolvedRoot, absTarget, 0)
	if err != nil {
		t.Fatalf("ReadRegularFileUnderRoot(resolvedRoot, unresolvedTarget): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("mismatch: got %q", got)
	}

	got, err = safefs.ReadRegularFileUnderRoot(root, resolvedTarget, 0)
	if err != nil {
		t.Fatalf("ReadRegularFileUnderRoot(unresolvedRoot, resolvedTarget): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("mismatch: got %q", got)
	}

	// 4. Relative rootDir (e.g. ".") and StatRegularFileUnderRoot.
	t.Chdir(root)
	got, err = safefs.ReadRegularFileUnderRoot(".", "sub/main.go", 0)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadRegularFileUnderRoot('.', rel): got=%q err=%v", got, err)
	}
	fi, err := safefs.StatRegularFileUnderRoot(".", "sub/main.go", 1024)
	if err != nil || fi.Size() != int64(len(want)) {
		t.Fatalf("StatRegularFileUnderRoot('.', rel): fi=%v err=%v", fi, err)
	}
}

func TestReadRegularFileUnderRoot_SymlinkAndTraversalAttacks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}

	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.txt")
	writeTestFile(t, secretPath, []byte("secret_token_do_not_leak"))
	writeTestFile(t, filepath.Join(outside, "dir", "nested.txt"), []byte("secret_nested"))

	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "real.txt"), []byte("safe"))
	writeTestFile(t, filepath.Join(root, "sub", "inner.txt"), []byte("inner"))

	// External file symlink.
	if err := os.Symlink(secretPath, filepath.Join(root, "ext_link.txt")); err != nil {
		t.Fatalf("symlink ext_link: %v", err)
	}
	// Internal file symlink.
	if err := os.Symlink(filepath.Join(root, "real.txt"), filepath.Join(root, "int_link.txt")); err != nil {
		t.Fatalf("symlink int_link: %v", err)
	}
	// Relative internal file symlink.
	if err := os.Symlink("real.txt", filepath.Join(root, "rel_int_link.txt")); err != nil {
		t.Fatalf("symlink rel_int_link: %v", err)
	}
	// Dangling symlink.
	if err := os.Symlink(filepath.Join(outside, "missing.txt"), filepath.Join(root, "dangling.txt")); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}
	// External symlinked intermediate directory.
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "ext_dir")); err != nil {
		t.Fatalf("symlink ext_dir: %v", err)
	}
	// Internal symlinked intermediate directory.
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "int_dir")); err != nil {
		t.Fatalf("symlink int_dir: %v", err)
	}

	symlinkCases := []struct {
		name string
		path string
	}{
		{"external_file_symlink_rel", "ext_link.txt"},
		{"external_file_symlink_abs", filepath.Join(root, "ext_link.txt")},
		{"internal_file_symlink", "int_link.txt"},
		{"relative_internal_file_symlink", "rel_int_link.txt"},
		{"dangling_symlink", "dangling.txt"},
		{"external_symlink_dir", "ext_dir/nested.txt"},
		{"internal_symlink_dir", "int_dir/inner.txt"},
		{"directory_target", "sub"},
	}
	for _, tc := range symlinkCases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := safefs.ReadRegularFileUnderRoot(root, tc.path, 0)
			if !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
				t.Fatalf("path %q: got data=%q err=%v, want ErrSymlinkOrNonRegular", tc.path, data, err)
			}
		})
	}

	escapeCases := []struct {
		name string
		path string
	}{
		{"empty_path", ""},
		{"whitespace_path", "   "},
		{"dot_path", "."},
		{"root_itself", root},
		{"dotdot_relative", "../secret.txt"},
		{"nested_dotdot_escape", "sub/../../secret.txt"},
		{"nested_dotdot_internal", "sub/../real.txt"},
		{"abs_outside", secretPath},
		{"raw_abs_dotdot", root + "/../outside/secret.txt"},
		{"nul_byte", "real.txt\x00.go"},
	}
	for _, tc := range escapeCases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := safefs.ReadRegularFileUnderRoot(root, tc.path, 0)
			if !errors.Is(err, safefs.ErrPathEscape) {
				t.Fatalf("path %q: got data=%q err=%v, want ErrPathEscape", tc.path, data, err)
			}
		})
	}

	// Missing file preserves os.ErrNotExist.
	if _, err := safefs.ReadRegularFileUnderRoot(root, "does_not_exist.txt", 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: err=%v, want os.ErrNotExist", err)
	}
}

func TestReadRegularFileUnderRoot_SizeLimits(t *testing.T) {
	root := t.TempDir()

	// Exact boundary allowed, +1 byte rejected.
	exact := bytes.Repeat([]byte("a"), 128)
	over := bytes.Repeat([]byte("b"), 129)
	writeTestFile(t, filepath.Join(root, "exact.txt"), exact)
	writeTestFile(t, filepath.Join(root, "over.txt"), over)

	got, err := safefs.ReadRegularFileUnderRoot(root, "exact.txt", 128)
	if err != nil || !bytes.Equal(got, exact) {
		t.Fatalf("exact limit read failed: len=%d err=%v", len(got), err)
	}
	if _, err := safefs.ReadRegularFileUnderRoot(root, "over.txt", 128); !errors.Is(err, safefs.ErrFileTooLarge) {
		t.Fatalf("over limit read: err=%v, want ErrFileTooLarge", err)
	}

	// Default 16 MiB limit: create 16 MiB + 64 bytes file.
	giantPath := filepath.Join(root, "giant.go")
	giantData := bytes.Repeat([]byte("// pad line\n"), int((safefs.DefaultMaxSourceFileBytes+64)/12)+1)
	writeTestFile(t, giantPath, giantData)
	if _, err := safefs.ReadRegularFileUnderRoot(root, "giant.go", 0); !errors.Is(err, safefs.ErrFileTooLarge) {
		t.Fatalf("default 16 MiB limit: err=%v, want ErrFileTooLarge", err)
	}
}

func TestReadRegularFileBounded_Fallback(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "ok.go")
	writeTestFile(t, realFile, []byte("package ok\n"))

	got, err := safefs.ReadRegularFileBounded(realFile, 1024)
	if err != nil || string(got) != "package ok\n" {
		t.Fatalf("ReadRegularFileBounded(ok): got=%q err=%v", got, err)
	}

	overFile := filepath.Join(dir, "big.go")
	writeTestFile(t, overFile, []byte(strings.Repeat("x", 2048)))
	if _, err := safefs.ReadRegularFileBounded(overFile, 1024); !errors.Is(err, safefs.ErrFileTooLarge) {
		t.Fatalf("ReadRegularFileBounded(big): err=%v, want ErrFileTooLarge", err)
	}

	if runtime.GOOS != "windows" {
		sym := filepath.Join(dir, "sym.go")
		if err := os.Symlink(realFile, sym); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := safefs.ReadRegularFileBounded(sym, 1024); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
			t.Fatalf("ReadRegularFileBounded(sym): err=%v, want ErrSymlinkOrNonRegular", err)
		}
	}

	if _, err := safefs.ReadRegularFileBounded(filepath.Join(dir, "missing.go"), 1024); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadRegularFileBounded(missing): err=%v, want os.ErrNotExist", err)
	}
}

func TestCheckRegularDirUnderRoot_And_DirEntryHelpers(t *testing.T) {
	if safefs.IsRegularDirEntry(nil) {
		t.Fatal("IsRegularDirEntry(nil) = true")
	}
	if safefs.IsSymlinkDirEntry(nil) {
		t.Fatal("IsSymlinkDirEntry(nil) = true")
	}

	root := t.TempDir()
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(root, "pkg", "a.go"), []byte("package a\n"))
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(root, "sym_ext_dir")); err != nil {
			t.Fatalf("symlink dir: %v", err)
		}
		if err := os.Symlink(filepath.Join(root, "pkg"), filepath.Join(root, "sym_int_dir")); err != nil {
			t.Fatalf("symlink int dir: %v", err)
		}
		if err := os.Symlink(filepath.Join(root, "pkg", "a.go"), filepath.Join(root, "sym_file.go")); err != nil {
			t.Fatalf("symlink file: %v", err)
		}
	}

	if err := safefs.CheckRegularDirUnderRoot(root, "pkg"); err != nil {
		t.Fatalf("CheckRegularDirUnderRoot(pkg): %v", err)
	}
	if err := safefs.CheckRegularDirUnderRoot(root, "pkg/a.go"); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
		t.Fatalf("CheckRegularDirUnderRoot(file): err=%v, want ErrSymlinkOrNonRegular", err)
	}
	if err := safefs.CheckRegularDirUnderRoot(root, "../outside"); !errors.Is(err, safefs.ErrPathEscape) {
		t.Fatalf("CheckRegularDirUnderRoot(escape): err=%v, want ErrPathEscape", err)
	}

	if runtime.GOOS != "windows" {
		if err := safefs.CheckRegularDirUnderRoot(root, "sym_ext_dir"); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
			t.Fatalf("CheckRegularDirUnderRoot(sym_ext_dir): err=%v, want ErrSymlinkOrNonRegular", err)
		}
		if err := safefs.CheckRegularDirUnderRoot(root, "sym_int_dir"); !errors.Is(err, safefs.ErrSymlinkOrNonRegular) {
			t.Fatalf("CheckRegularDirUnderRoot(sym_int_dir): err=%v, want ErrSymlinkOrNonRegular", err)
		}
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	byName := make(map[string]fs.DirEntry, len(entries))
	for _, e := range entries {
		byName[e.Name()] = e
	}
	if safefs.IsRegularDirEntry(byName["pkg"]) {
		t.Fatal("IsRegularDirEntry(dir) = true")
	}
	if runtime.GOOS != "windows" {
		if safefs.IsRegularDirEntry(byName["sym_file.go"]) || !safefs.IsSymlinkDirEntry(byName["sym_file.go"]) {
			t.Fatalf("unexpected DirEntry helper result for symlink file: type=%v", byName["sym_file.go"].Type())
		}
		if safefs.IsRegularDirEntry(byName["sym_ext_dir"]) || !safefs.IsSymlinkDirEntry(byName["sym_ext_dir"]) {
			t.Fatalf("unexpected DirEntry helper result for symlink dir: type=%v", byName["sym_ext_dir"].Type())
		}
	}
}
