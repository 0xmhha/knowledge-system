package sqlite

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOpenPrivatePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permissions are not enforced on Windows")
	}

	t.Run("new writable DB created with 0600", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "fresh.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := st.Migrate(); err != nil {
			_ = st.Close()
			t.Fatalf("Migrate: %v", err)
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			p := dbPath + suffix
			info, statErr := os.Stat(p)
			if statErr != nil {
				if suffix == "" {
					t.Fatalf("Stat(%s): %v", p, statErr)
				}
				continue
			}
			perm := info.Mode().Perm()
			if perm&0o077 != 0 || perm != 0o600 {
				t.Errorf("%s mode = %04o, want 0600 (no group/other bits)", p, perm)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("existing broad DB and sidecars tightened to 0600 on Open", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "broad.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open initial: %v", err)
		}
		if err := st.Migrate(); err != nil {
			_ = st.Close()
			t.Fatalf("Migrate: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close initial: %v", err)
		}
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			if p == dbPath {
				if err := os.Chmod(p, 0o644); err != nil {
					t.Fatalf("Chmod %s: %v", p, err)
				}
			} else {
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatalf("WriteFile %s: %v", p, err)
				}
				_ = os.Chmod(p, 0o644)
			}
		}

		reopened, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open existing: %v", err)
		}
		defer func() { _ = reopened.Close() }()

		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			info, statErr := os.Stat(p)
			if statErr != nil {
				continue
			}
			perm := info.Mode().Perm()
			if perm&0o077 != 0 || perm != 0o600 {
				t.Errorf("%s mode = %04o after Open, want 0600", p, perm)
			}
		}
	})

	t.Run("OpenReadOnly does not chmod existing DB", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "ro.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := st.Migrate(); err != nil {
			_ = st.Close()
			t.Fatalf("Migrate: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := os.Chmod(dbPath, 0o644); err != nil {
			t.Fatalf("Chmod: %v", err)
		}

		ro, err := OpenReadOnly(dbPath)
		if err != nil {
			t.Fatalf("OpenReadOnly: %v", err)
		}
		defer func() { _ = ro.Close() }()

		info, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o644 {
			t.Errorf("OpenReadOnly changed mode to %04o, want 0644", perm)
		}
	})

	t.Run("memory paths skip filesystem pre-creation", func(t *testing.T) {
		tmp := t.TempDir()
		t.Chdir(tmp)
		for _, mem := range []string{":memory:", "file::memory:", "file::memory:?cache=shared"} {
			st, err := Open(mem)
			if err != nil {
				t.Fatalf("Open(%q): %v", mem, err)
			}
			_ = st.Close()
		}
		for _, name := range []string{":memory:", "file::memory:"} {
			if _, err := os.Stat(filepath.Join(tmp, name)); !os.IsNotExist(err) {
				t.Errorf("memory path %q created filesystem file: %v", name, err)
			}
		}
	})
}
