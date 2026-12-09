package redact

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

type codedErr struct {
	code string
	msg  string
}

func (e codedErr) Error() string      { return e.msg }
func (e codedErr) PublicCode() string { return e.code }

func TestRedactText_PathsSQLiteAndSecrets(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		required  []string
	}{
		{
			name:      "macOS user path in path error",
			input:     "open /Users/alice/secret/repo/foo.go: no such file or directory",
			forbidden: []string{"/Users/alice", "secret/repo/foo.go"},
			required:  []string{"[REDACTED_PATH]", "no such file or directory"},
		},
		{
			name:      "unix host paths",
			input:     "paths: /home/bob/key /var/db/app.sqlite /tmp/scratch.txt /private/tmp/x /etc/passwd",
			forbidden: []string{"/home/bob", "/var/db", "/tmp/scratch.txt", "/private/tmp", "/etc/passwd"},
			required:  []string{"[REDACTED_PATH]"},
		},
		{
			name:      "windows path",
			input:     `failed reading C:\Users\alice\secret\config.yaml: access denied`,
			forbidden: []string{`C:\Users\alice`, `config.yaml`},
			required:  []string{"[REDACTED_PATH]", "access denied"},
		},
		{
			name:      "sqlite internal errors",
			input:     `SQLITE_ERROR: table chunks has no column named internal_hash; no such table: private_meta; UNIQUE constraint failed: nodes.pk`,
			forbidden: []string{"SQLITE_ERROR", "table chunks", "internal_hash", "private_meta", "UNIQUE constraint failed"},
			required:  []string{"[REDACTED_DB_ERROR]"},
		},
		{
			name:      "sqlite dotted identifiers",
			input:     `no such column: vc.drift_status; table main.vector_chunks has no column named vc.foo`,
			forbidden: []string{"vc", "drift_status", "main", "vector_chunks", "foo"},
			required:  []string{"[REDACTED_DB_ERROR]"},
		},
		{
			name:      "secret tokens",
			input:     `auth failed: AKIAIOSFODNN7EXAMPLE ghp_abcdef1234567890abcd sk-proj-secret1234567890 Authorization: Bearer super.secret.jwt==`,
			forbidden: []string{"AKIAIOSFODNN7EXAMPLE", "ghp_abcdef1234567890abcd", "sk-proj-secret1234567890", "super.secret.jwt=="},
			required:  []string{"[REDACTED_TOKEN]", "Bearer [REDACTED_TOKEN]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactText(tc.input)
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Fatalf("redacted output still contains %q: %q", f, got)
				}
			}
			for _, req := range tc.required {
				if !strings.Contains(got, req) {
					t.Fatalf("redacted output missing %q: %q", req, got)
				}
			}
		})
	}
}

func TestSanitizeError(t *testing.T) {
	t.Run("nil error", func(t *testing.T) {
		pe := SanitizeError("op", nil)
		if pe.Code != "" || pe.Message != "" {
			t.Fatalf("expected empty PublicError for nil, got %+v", pe)
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		pe := SanitizeError("search", fmt.Errorf("aborted: %w", context.Canceled))
		if pe.Code != "request_canceled" {
			t.Fatalf("Code = %q, want request_canceled", pe.Code)
		}
	})

	t.Run("context deadline exceeded", func(t *testing.T) {
		pe := SanitizeError("search", fmt.Errorf("timed out: %w", context.DeadlineExceeded))
		if pe.Code != "request_timeout" {
			t.Fatalf("Code = %q, want request_timeout", pe.Code)
		}
	})

	t.Run("os.ErrNotExist hides raw path", func(t *testing.T) {
		rawErr := &os.PathError{
			Op:   "open",
			Path: "/Users/alice/secret/repo/foo.go",
			Err:  os.ErrNotExist,
		}
		pe := SanitizeError("read_file", rawErr)
		if pe.Code != "not_found" {
			t.Fatalf("Code = %q, want not_found", pe.Code)
		}
		if strings.Contains(pe.Error(), "/Users/alice") {
			t.Fatalf("SanitizeError leaked path: %q", pe.Error())
		}
	})

	t.Run("os.ErrPermission", func(t *testing.T) {
		pe := SanitizeError("write_file", fmt.Errorf("open /etc/shadow: %w", os.ErrPermission))
		if pe.Code != "permission_denied" {
			t.Fatalf("Code = %q, want permission_denied", pe.Code)
		}
		if strings.Contains(pe.Error(), "/etc/shadow") {
			t.Fatalf("SanitizeError leaked path: %q", pe.Error())
		}
	})

	t.Run("os.ErrInvalid", func(t *testing.T) {
		pe := SanitizeError("parse", fmt.Errorf("bad input: %w", os.ErrInvalid))
		if pe.Code != "invalid_request" {
			t.Fatalf("Code = %q, want invalid_request", pe.Code)
		}
	})

	t.Run("PublicCode interface error", func(t *testing.T) {
		err := codedErr{
			code: "invalid_request",
			msg:  "invalid path /Users/alice/secret/repo/foo.go",
		}
		pe := SanitizeError("tool", err)
		if pe.PublicCode() != "invalid_request" {
			t.Fatalf("PublicCode() = %q, want invalid_request", pe.PublicCode())
		}
		if strings.Contains(pe.Error(), "/Users/alice") {
			t.Fatalf("PublicCode error leaked raw path: %q", pe.Error())
		}
	})

	t.Run("unknown sqlite error falls back to operation_failed without leakage", func(t *testing.T) {
		err := errors.New("SQLITE_CORRUPT: database disk image at /Users/alice/.ks/db.sqlite malformed; table docs has no column named x")
		pe := SanitizeError("query_index", err)
		if pe.Code != "operation_failed" {
			t.Fatalf("Code = %q, want operation_failed", pe.Code)
		}
		if strings.Contains(pe.Message, "SQLITE") || strings.Contains(pe.Message, "/Users/alice") || strings.Contains(pe.Message, "table docs") {
			t.Fatalf("SanitizeError leaked internal details: %q", pe.Message)
		}
	})

	// Verify PublicError satisfies both error and PublicCode() interface.
	var errVal error = PublicError{Code: "operation_failed", Message: "failed"}
	var pubVal interface{ PublicCode() string } = PublicError{Code: "operation_failed", Message: "failed"}
	if errVal.Error() != "failed" || pubVal.PublicCode() != "operation_failed" {
		t.Fatalf("PublicError interface contract mismatch")
	}
}
