package redact

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
)

const (
	redactedPath    = "[REDACTED_PATH]"
	redactedToken   = "[REDACTED_TOKEN]"
	redactedDBError = "[REDACTED_DB_ERROR]"
)

var (
	bearerTokenPattern      = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
	awsKeyPattern           = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	githubTokenPattern      = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,})\b`)
	secretKeyPattern        = regexp.MustCompile(`\bsk-(?:ant-|proj-)?[A-Za-z0-9_-]{8,}\b`)
	unixPathPattern         = regexp.MustCompile(`/(?:Users|home|var|tmp|private|etc|opt|srv|root|Volumes)(?:/[^\s"'` + "`" + `<>|;:,()\[\]{}]*)+`)
	windowsPathPattern      = regexp.MustCompile(`(?i)\b[A-Z]:[/\\](?:[^\s"'` + "`" + `<>|;:,()\[\]{}]+[/\\]?)*`)
	sqliteTableColPattern   = regexp.MustCompile(`(?i)\btable\s+\S+\s+has\s+no\s+column(?:\s+named\s+[^\s:;,]+)?`)
	sqliteNoSuchPattern     = regexp.MustCompile(`(?i)\bno\s+such\s+(?:table|column|index|trigger|view):\s*[^\s;,]+`)
	sqliteConstraintPattern = regexp.MustCompile(`(?i)\b(?:UNIQUE|FOREIGN KEY|NOT NULL|CHECK)\s+constraint\s+failed(?::\s*[^\n;]+)?`)
	sqliteSyntaxPattern     = regexp.MustCompile(`(?i)\bsyntax\s+error\s+near\s+"[^"]*"`)
	sqliteCodePattern       = regexp.MustCompile(`\bSQLITE_[A-Z0-9_]+\b`)
)

// PublicError represents a sanitized, caller-safe error with a structured
// machine-readable code and redacted human-readable message.
type PublicError struct {
	Code    string
	Message string
}

// Error implements the error interface.
func (e PublicError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return e.Code
	}
	return "operation failed"
}

// PublicCode returns the structured error code for safe propagation across
// trust boundaries.
func (e PublicError) PublicCode() string {
	return e.Code
}

// RedactText scrubs host file paths, SQLite internal diagnostics, and common
// secret token formats from arbitrary text.
func RedactText(s string) string {
	if s == "" {
		return ""
	}

	out := bearerTokenPattern.ReplaceAllString(s, "Bearer "+redactedToken)
	out = awsKeyPattern.ReplaceAllString(out, redactedToken)
	out = githubTokenPattern.ReplaceAllString(out, redactedToken)
	out = secretKeyPattern.ReplaceAllString(out, redactedToken)

	out = unixPathPattern.ReplaceAllString(out, redactedPath)
	out = windowsPathPattern.ReplaceAllString(out, redactedPath)

	out = sqliteTableColPattern.ReplaceAllString(out, redactedDBError)
	out = sqliteNoSuchPattern.ReplaceAllString(out, redactedDBError)
	out = sqliteConstraintPattern.ReplaceAllString(out, redactedDBError)
	out = sqliteSyntaxPattern.ReplaceAllString(out, redactedDBError)
	out = sqliteCodePattern.ReplaceAllString(out, redactedDBError)

	return out
}

// SanitizeError maps known context, filesystem, and typed public errors to
// safe structured codes without leaking raw paths, tokens, or SQLite details.
func SanitizeError(toolOrOp string, err error) PublicError {
	if err == nil {
		return PublicError{}
	}

	switch {
	case errors.Is(err, context.Canceled):
		return PublicError{
			Code:    "request_canceled",
			Message: formatSafeMessage(toolOrOp, "request canceled"),
		}
	case errors.Is(err, context.DeadlineExceeded):
		return PublicError{
			Code:    "request_timeout",
			Message: formatSafeMessage(toolOrOp, "request timed out"),
		}
	case errors.Is(err, os.ErrNotExist):
		return PublicError{
			Code:    "not_found",
			Message: formatSafeMessage(toolOrOp, "requested resource not found"),
		}
	case errors.Is(err, os.ErrPermission):
		return PublicError{
			Code:    "permission_denied",
			Message: formatSafeMessage(toolOrOp, "permission denied"),
		}
	case errors.Is(err, os.ErrInvalid):
		return PublicError{
			Code:    "invalid_request",
			Message: formatSafeMessage(toolOrOp, "invalid request"),
		}
	}

	var pub interface{ PublicCode() string }
	if errors.As(err, &pub) {
		if code := strings.TrimSpace(pub.PublicCode()); code != "" {
			msg := strings.TrimSpace(RedactText(err.Error()))
			if msg == "" {
				msg = formatSafeMessage(toolOrOp, code)
			}
			return PublicError{
				Code:    code,
				Message: msg,
			}
		}
	}

	return PublicError{
		Code:    "operation_failed",
		Message: formatSafeMessage(toolOrOp, "operation failed"),
	}
}

func formatSafeMessage(toolOrOp, detail string) string {
	op := strings.TrimSpace(RedactText(toolOrOp))
	if op == "" {
		return detail
	}
	return op + ": " + detail
}
