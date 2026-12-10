#!/usr/bin/env bash
# Pure-Go v2 patch candidate build, test-gate, and blue-green rollback smoke.
set -euo pipefail
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="${KS_PATCH_SMOKE_DIR:-$(mktemp -d)}"
src="$scratch/src"
data="$scratch/data"
mkdir -p "$src"
cp "$repo_root/testdata/wbs-smoke/go.mod" "$repo_root/testdata/wbs-smoke/main.go" \
  "$repo_root/testdata/wbs-smoke/main_test.go" "$repo_root/testdata/wbs-smoke/README.md" \
  "$repo_root/testdata/wbs-smoke/ontology-reviewed.yaml" "$src/"
git -C "$src" init -q
git -C "$src" add .
git -C "$src" -c commit.gpgsign=false -c user.name=Fixture -c user.email=fixture@example.org commit -qm base
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id ks-fixture \
  --source-mode committed --embedder hash --version base > "$scratch/base.log" 2>&1
printf '\nPatch candidate keeps the Alpha contract.\n' >> "$src/README.md"
git -C "$src" add README.md
git -C "$src" -c commit.gpgsign=false -c user.name=Fixture -c user.email=fixture@example.org commit -qm patch
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id ks-fixture \
  --source-mode committed --embedder hash --version held --hold-for-review \
  --gate-test-bin go --gate-test-arg test --gate-test-arg ./... > "$scratch/held.log" 2>&1
test "$(readlink "$data/current")" = base
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id ks-fixture \
  --source-mode committed --embedder hash --version promoted \
  --gate-test-bin go --gate-test-arg test --gate-test-arg ./... > "$scratch/promoted.log" 2>&1
test "$(readlink "$data/current")" = promoted
"$repo_root/bin/cks" rollback base --out "$data" > "$scratch/rollback-base.log" 2>&1
test "$(readlink "$data/current")" = base
"$repo_root/bin/cks" knowledge pending --db "$data/current/graph_v2.db" > "$scratch/pending.json"
echo "Patch candidate gate and rollback smoke passed: $scratch"
