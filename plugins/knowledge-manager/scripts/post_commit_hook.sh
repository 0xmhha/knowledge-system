#!/bin/sh
# CKS v2 Git post-commit hook template (non-blocking, POSIX sh).
#
# Installation:
#   cp plugins/knowledge-manager/scripts/post_commit_hook.sh .git/hooks/post-commit
#   chmod 0755 .git/hooks/post-commit
#
# Optional environment variables:
#   CKS_V2_DB        Path to SQLite v2 database (default: <repo_root>/.cks/graph_v2.db)
#   CKS_AUTO_REINDEX Set to 1 to opt into non-blocking background refresh on commit
#                    (default: 0, log-only). Never auto-promotes unreviewed decisions.
#   CKS_EMBEDDER     Optional embedding backend for --with-knowledge (e.g. hash|ollama)
#   CKS_EMBED_MODEL  Optional embedding model name for --with-knowledge (e.g. qwen3-embedding:0.6b)
#   CKS_HOOK_LOG     Log file path (default: <dirname(CKS_V2_DB)>/post-commit.log)
#
# Design principles:
#   1. Never blocks developer commits (always exits 0, even on missing tools/DB).
#   2. Respects approval-first discipline: background refresh only updates the
#      local graph/vector index and never auto-promotes unreviewed semantic
#      decisions or mutates approved knowledge packs.

set -eu

# 1. Resolve repository root cleanly; exit 0 outside a git worktree.
REPO_ROOT=$(git rev-parse --show-toplevel 2>/dev/null || true)
if [ -z "$REPO_ROOT" ] || [ ! -d "$REPO_ROOT" ]; then
    exit 0
fi

# 2. Verify SQLite v2 DB exists (.cks/graph_v2.db or $CKS_V2_DB).
DB_PATH="${CKS_V2_DB:-$REPO_ROOT/.cks/graph_v2.db}"
if [ ! -f "$DB_PATH" ]; then
    exit 0
fi

# 3. Verify at least one CKS/CKG binary is installed in PATH.
CKG_BIN=$(command -v ckg 2>/dev/null || true)
CKS_BIN=$(command -v cks 2>/dev/null || true)
if [ -z "$CKG_BIN" ] && [ -z "$CKS_BIN" ]; then
    exit 0
fi

# 4. Collect changed files in HEAD; exit 0 on empty commits.
CHANGED_FILES=$(git -C "$REPO_ROOT" diff-tree --no-commit-id --name-only -r HEAD 2>/dev/null || true)
if [ -z "$CHANGED_FILES" ]; then
    exit 0
fi

CHANGED_COUNT=$(printf '%s\n' "$CHANGED_FILES" | wc -l | tr -d ' ')
HEAD_SHA=$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || printf 'unknown')
CKS_DIR=$(dirname "$DB_PATH")
LOG_FILE="${CKS_HOOK_LOG:-$CKS_DIR/post-commit.log}"
STAMP=$(date -u +"%Y-%m-%dT%H:%M:%SZ" 2>/dev/null || printf 'unknown-time')

# Best-effort log helper (never fails the hook).
log_line() {
    if [ -w "$CKS_DIR" ] || [ -w "$LOG_FILE" ]; then
        printf '%s\n' "$1" >> "$LOG_FILE" 2>/dev/null || true
    fi
}

log_line "[$STAMP] post-commit head=$HEAD_SHA changed_files=$CHANGED_COUNT auto_reindex=${CKS_AUTO_REINDEX:-0}"
printf '%s\n' "$CHANGED_FILES" | while IFS= read -r rel_path; do
    [ -n "$rel_path" ] && log_line "  changed: $rel_path"
done

# 5. Opt-in background refresh only when CKS_AUTO_REINDEX=1.
if [ "${CKS_AUTO_REINDEX:-0}" != "1" ]; then
    exit 0
fi

# Launch detached background refresh so git commit returns immediately.
# Note: Only refreshes the local graph_v2.db index; never auto-promotes
# unreviewed decisions or alters approved pack locks.
if [ -n "$CKG_BIN" ]; then
    set -- build --v2 --with-knowledge --src "$REPO_ROOT" --out "$CKS_DIR" --force
    if [ -n "${CKS_EMBEDDER:-}" ]; then
        set -- "$@" --embedder "$CKS_EMBEDDER"
    fi
    if [ -n "${CKS_EMBED_MODEL:-}" ]; then
        set -- "$@" --embed-model "$CKS_EMBED_MODEL"
    fi
    (
        nohup "$CKG_BIN" "$@" >> "$LOG_FILE" 2>&1 </dev/null &
    ) >/dev/null 2>&1 || true
    log_line "[$STAMP] triggered background ckg build --v2 --with-knowledge (out=$CKS_DIR embedder=${CKS_EMBEDDER:-default} embed_model=${CKS_EMBED_MODEL:-default})"
else
    log_line "[$STAMP] ckg binary not found; skipping automatic graph_v2.db rebuild (cks requires explicit reviewed setup)"
fi

exit 0
