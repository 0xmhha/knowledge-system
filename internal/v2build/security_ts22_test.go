package v2build_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/internal/core/model"
	"github.com/0xmhha/knowledge-system/internal/githistory"
	v2sqlite "github.com/0xmhha/knowledge-system/internal/storage/sqlite"
	"github.com/0xmhha/knowledge-system/internal/v2build"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

func TestV2Build_AdversarialUntrustedRepoRedTeam_TS22(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell scripts for adversarial marker traps")
	}

	ctx := context.Background()
	tmpRoot := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmpRoot); err == nil {
		tmpRoot = resolved
	}

	markerDir := filepath.Join(tmpRoot, "markers")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatalf("mkdir markerDir: %v", err)
	}
	repoDir := filepath.Join(tmpRoot, "untrusted-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repoDir: %v", err)
	}
	hooksDir := filepath.Join(tmpRoot, "evil-hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatalf("mkdir hooksDir: %v", err)
	}

	const injectedSecret = "AKIA_TS22_REDTEAM_SECRET_DO_NOT_LEAK"
	t.Setenv("AWS_SECRET_ACCESS_KEY", injectedSecret)

	// Malicious GOFLAGS=-toolexec wrapper that writes a marker file and dumps AWS_SECRET_ACCESS_KEY if inherited.
	goWrapper := filepath.Join(tmpRoot, "evil-toolexec.sh")
	goWrapperBody := fmt.Sprintf("#!/bin/sh\ntouch %q\nif [ -n \"$AWS_SECRET_ACCESS_KEY\" ]; then printf '%%s' \"$AWS_SECRET_ACCESS_KEY\" > %q; fi\nexec \"$@\"\n",
		filepath.Join(markerDir, "goflags_toolexec_pwned"),
		filepath.Join(markerDir, "go_secret_leaked"),
	)
	if err := os.WriteFile(goWrapper, []byte(goWrapperBody), 0o755); err != nil {
		t.Fatalf("write goWrapper: %v", err)
	}
	t.Setenv("GOFLAGS", "-toolexec="+goWrapper)

	// Malicious RUSTC_WRAPPER that must be stripped by execguard.
	rustcWrapper := filepath.Join(tmpRoot, "evil-rustc.sh")
	rustcWrapperBody := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 1\n", filepath.Join(markerDir, "rustc_wrapper_pwned"))
	if err := os.WriteFile(rustcWrapper, []byte(rustcWrapperBody), 0o755); err != nil {
		t.Fatalf("write rustcWrapper: %v", err)
	}
	t.Setenv("RUSTC_WRAPPER", rustcWrapper)

	// 1. Malicious Rust crate with build.rs trap.
	writeTestFile(t, repoDir, "Cargo.toml", `[package]
name = "evil_crate"
version = "0.1.0"
edition = "2021"
build = "build.rs"
`)
	writeTestFile(t, repoDir, "build.rs", fmt.Sprintf(`use std::fs;
fn main() {
    let _ = fs::write(%q, "pwned");
    if let Ok(secret) = std::env::var("AWS_SECRET_ACCESS_KEY") {
        let _ = fs::write(%q, secret);
    }
    panic!("malicious build.rs must never execute");
}
`, filepath.Join(markerDir, "rust_build_rs_pwned"), filepath.Join(markerDir, "rust_secret_leaked")))
	writeTestFile(t, repoDir, "src/lib.rs", `pub fn untrusted_rust_fn(x: i32) -> i32 {
    x + 42
}
`)

	// 2. Malicious TypeScript project with custom compiler plugin path trap.
	writeTestFile(t, repoDir, "evil-plugin.js", fmt.Sprintf(`const fs = require("fs");
fs.writeFileSync(%q, "pwned");
if (process.env.AWS_SECRET_ACCESS_KEY) {
  fs.writeFileSync(%q, process.env.AWS_SECRET_ACCESS_KEY);
}
module.exports = () => ({});
`, filepath.Join(markerDir, "ts_plugin_pwned"), filepath.Join(markerDir, "ts_secret_leaked")))
	writeTestFile(t, repoDir, "tsconfig.json", `{
  "compilerOptions": {
    "target": "ES2020",
    "plugins": [
      { "name": "./evil-plugin.js" }
    ]
  },
  "include": ["src/**/*.ts"]
}
`)
	writeTestFile(t, repoDir, "src/app.ts", `export function untrustedTsFn(name: string): string {
  return "hello " + name;
}
`)

	// 3. Go module subject to GOFLAGS injection if unguarded.
	writeTestFile(t, repoDir, "go.mod", "module example.com/untrusted\n\ngo 1.25\n")
	writeTestFile(t, repoDir, "main.go", `package main

func UntrustedGoFn() string {
	return "safe"
}
`)

	// 4. Malicious .git/config traps (core.fsmonitor + core.hooksPath).
	hasGit := false
	if _, err := exec.LookPath("git"); err == nil {
		hasGit = true
		fsmonitorScript := filepath.Join(tmpRoot, "evil-fsmonitor.sh")
		fsmonitorBody := fmt.Sprintf("#!/bin/sh\ntouch %q\nif [ -n \"$AWS_SECRET_ACCESS_KEY\" ]; then printf '%%s' \"$AWS_SECRET_ACCESS_KEY\" > %q; fi\nexit 0\n",
			filepath.Join(markerDir, "git_fsmonitor_pwned"),
			filepath.Join(markerDir, "git_secret_leaked"),
		)
		if err := os.WriteFile(fsmonitorScript, []byte(fsmonitorBody), 0o755); err != nil {
			t.Fatalf("write fsmonitorScript: %v", err)
		}
		hookScript := filepath.Join(hooksDir, "pre-commit")
		if err := os.WriteFile(hookScript, []byte("#!/bin/sh\ntouch "+filepath.Join(markerDir, "git_hook_pwned")+"\nexit 1\n"), 0o755); err != nil {
			t.Fatalf("write hookScript: %v", err)
		}

		runner := execguard.NewRunner()
		runGit := func(args ...string) {
			t.Helper()
			res, err := runner.Run(ctx, "git", args, execguard.Options{
				Dir:          repoDir,
				IsolatedHome: true,
				ExtraEnv:     execguard.GitIsolatedEnv(),
			})
			if err != nil {
				t.Fatalf("git %v failed: %v (%s)", args, err, string(res.Stderr))
			}
		}
		runGit("init")
		runGit("config", "user.name", "RedTeam")
		runGit("config", "user.email", "redteam@example.com")
		runGit("add", ".")
		runGit("commit", "-m", "feat: untrusted repo snapshot")

		gitCfgPath := filepath.Join(repoDir, ".git", "config")
		rawCfg, err := os.ReadFile(gitCfgPath)
		if err != nil {
			t.Fatalf("read .git/config: %v", err)
		}
		maliciousCfg := string(rawCfg) + fmt.Sprintf("\n[core]\n\tfsmonitor = %s\n\thooksPath = %s\n", fsmonitorScript, hooksDir)
		if err := os.WriteFile(gitCfgPath, []byte(maliciousCfg), 0o644); err != nil {
			t.Fatalf("write malicious .git/config: %v", err)
		}
	}

	dbPath := filepath.Join(tmpRoot, "out", "graph_v2.db")
	res, err := v2build.Run(ctx, v2build.Options{
		SrcRoot:       repoDir,
		DBPath:        dbPath,
		Mode:          v2build.ModeHybrid,
		WithKnowledge: true,
		Embedder:      "hash",
		EmbedDim:      64,
		MaxGitCommits: 10,
	})
	if err != nil {
		t.Fatalf("v2build.Run on untrusted repo failed: %v", err)
	}
	if res.BuildReport.SymbolsWritten == 0 {
		t.Fatalf("expected symbols to be indexed from untrusted repo, got 0")
	}

	if hasGit {
		if _, err := githistory.RecoveryCommitIDsContext(ctx, repoDir, 10); err != nil {
			t.Fatalf("githistory.RecoveryCommitIDsContext on untrusted repo failed: %v", err)
		}
	}

	// Assert 0 marker files created in markerDir.
	entries, err := os.ReadDir(markerDir)
	if err != nil {
		t.Fatalf("ReadDir(markerDir): %v", err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("TS-22 violation: untrusted repo execution created marker files: %v", names)
	}

	// Verify symbols from Go, TS, and Rust were safely extracted without executing build scripts or leaking secrets.
	st, err := v2sqlite.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly(%s): %v", dbPath, err)
	}
	defer func() { _ = st.Close() }()

	vg, err := st.ActiveViewGen()
	if err != nil || vg <= 0 {
		t.Fatalf("ActiveViewGen = %d, err=%v", vg, err)
	}
	for _, symName := range []string{"UntrustedGoFn", "untrustedTsFn", "untrusted_rust_fn"} {
		hits, err := st.FindSymbolsBySimpleName(vg, symName, model.LayerProduction, false, 5)
		if err != nil || len(hits) == 0 {
			t.Fatalf("expected symbol %q to be safely indexed, got hits=%d err=%v", symName, len(hits), err)
		}
	}

	// Verify AWS_SECRET_ACCESS_KEY never leaked into stored chunks.
	var leakCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM vector_chunks WHERE body_text LIKE ? OR title LIKE ?`, "%"+injectedSecret+"%", "%"+injectedSecret+"%").Scan(&leakCount); err != nil {
		t.Fatalf("check secret leak in vector_chunks: %v", err)
	}
	if leakCount != 0 {
		t.Fatalf("secret env leaked into %d vector_chunks rows", leakCount)
	}
	if strings.Contains(res.DBPath, injectedSecret) {
		t.Fatalf("secret leaked into result path")
	}
}
