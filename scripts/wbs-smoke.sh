#!/usr/bin/env bash
# Pure-Go v2 structural smoke (CKS v2 + MCP pin-probe + rollback).
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="${KS_SMOKE_DIR:-$(mktemp -d)}"
src="$scratch/src"
dataset="$scratch/dataset"
config="$scratch/cks.yaml"
mkdir -p "$src"
cp "$repo_root/testdata/wbs-smoke/go.mod" "$repo_root/testdata/wbs-smoke/main.go" \
  "$repo_root/testdata/wbs-smoke/main_test.go" "$repo_root/testdata/wbs-smoke/README.md" \
  "$repo_root/testdata/wbs-smoke/ontology.yaml" "$src/"
git -C "$src" init -q
git -C "$src" add .
git -C "$src" -c commit.gpgsign=false -c user.name=Codex \
  -c user.email=codex@example.com commit -qm fixture

"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$dataset" \
  --embedder hash --version smoke --progress text > "$scratch/setup.log" 2>&1
"$repo_root/bin/cks" doctor --src "$src" --dataset "$dataset" > "$scratch/doctor.json"
"$repo_root/bin/cks" build --mode=ckg --src "$src" --db "$scratch/ckg-only.db" --json > "$scratch/ckg-build.json"
"$repo_root/bin/cks" ontology verify --pack "$src/ontology.yaml" > "$scratch/ontology-verify.json"
"$repo_root/bin/cks" ontology load --db "$dataset/current/graph_v2.db" --pack "$src/ontology.yaml" > "$scratch/ontology-load.json"
"$repo_root/bin/cks" ontology list --db "$dataset/current/graph_v2.db" > "$scratch/ontology-list.json"
"$repo_root/bin/cks" mcp gen-config --dataset-dir "$dataset/current" \
  --name ks-fixture --source-root "$src" \
  --graph-path "$dataset/current/graph_v2.db" \
  --sanitize-rules "$repo_root/configs/sanitization_rules.yaml" \
  --out "$config" > "$scratch/mcp-config.log"
python3 "$repo_root/scripts/wbs-mcp-pin-probe.py" "$repo_root/bin/cks" "$config" --once "Alpha" > "$scratch/mcp-probe.json"
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$dataset" \
  --embedder hash --version smoke-second --progress text > "$scratch/setup-2.log" 2>&1
test "$(readlink "$dataset/current")" = smoke-second
"$repo_root/bin/cks" rollback smoke --out "$dataset" > "$scratch/rollback.log" 2>&1
test "$(readlink "$dataset/current")" = smoke
printf 'Structural smoke reports: %s\n' "$scratch"
