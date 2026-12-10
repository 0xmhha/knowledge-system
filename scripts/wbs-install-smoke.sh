#!/usr/bin/env bash
# Multi-project Pure-Go v2 installation capability smoke.
# Hash embeddings verify deterministic wiring, not semantic answer quality.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
bin_dir="${KS_BIN_DIR:-$repo_root/bin}"
sanitize_rules="${KS_SANITIZE_RULES:-$repo_root/configs/sanitization_rules.yaml}"
scratch="${KS_INSTALL_SMOKE_DIR:-$(mktemp -d)}"
mkdir -p "$scratch"

"$bin_dir/cks" --help >/dev/null
"$bin_dir/ckg" --help >/dev/null
"$bin_dir/ckv" --help >/dev/null
"$bin_dir/cks-viewer" --help >/dev/null 2>&1

for kind in empty-go typescript unsupported-python; do
  src="$scratch/$kind/src"
  dataset="$scratch/$kind/dataset"
  config="$scratch/$kind/setup.yaml"
  mkdir -p "$src"
  printf '# Guide\nA committed guide for %s.\n' "$kind" > "$src/README.md"
  case "$kind" in
    empty-go) printf 'module example.com/empty\n\ngo 1.25\n' > "$src/go.mod" ;;
    typescript)
      printf 'export function greet(): string { return "hello"; }\n' > "$src/main.ts"
      printf 'node_modules/\n' > "$src/.gitignore"
      mkdir -p "$src/web/node_modules"
      printf 'export const stale = "must never be indexed";\n' > "$src/web/node_modules/noise.ts"
      ;;
    unsupported-python) printf 'def greet():\n    return "hello"\n' > "$src/main.py" ;;
  esac
  git -C "$src" init -q
  git -C "$src" add .
  git -C "$src" -c commit.gpgsign=false -c user.name=Codex \
    -c user.email=codex@example.com commit -qm fixture
  "$bin_dir/cks" init --engine v2 --src "$src" --dataset "$dataset" \
    --config-out "$config" --embedder hash > "$scratch/$kind/init.json"
  "$bin_dir/cks" setup --config "$config" --version auto \
    --progress text > "$scratch/$kind/setup.log" 2>&1
  "$bin_dir/cks" doctor --src "$src" --dataset "$dataset" \
    > "$scratch/$kind/doctor.json"
  mcp_config="$scratch/$kind/mcp.yaml"
  "$bin_dir/cks" mcp gen-config --dataset-dir "$dataset/current" \
    --graph-path "$dataset/current/graph_v2.db" \
    --name "ks-$kind" --source-root "$src" --sanitize-rules "$sanitize_rules" \
    --out "$mcp_config" \
    > "$scratch/$kind/mcp-config.log"
  python3 "$repo_root/scripts/wbs-mcp-pin-probe.py" "$bin_dir/cks" \
    "$mcp_config" --once "Where is the committed guide for $kind?" \
    > "$scratch/$kind/mcp.json"
  python3 "$repo_root/scripts/wbs-mcp-pin-probe.py" "$bin_dir/cks" \
    "$mcp_config" --once "Where is the committed guide for $kind?" \
    > "$scratch/$kind/mcp-restarted.json"
  if [[ "$kind" == typescript ]]; then
    python3 "$repo_root/scripts/wbs-mcp-pin-probe.py" "$bin_dir/cks" \
      "$mcp_config" --once "Where is greet function implemented?" \
      > "$scratch/$kind/mcp-code.json"
  fi
  python3 - "$bin_dir/cks" "$dataset/current/graph_v2.db" "$scratch/$kind/bridge.json" <<'PY'
import json, subprocess, sys
cks_bin, db_path, out_path = sys.argv[1:4]
reqs = [
    {"jsonrpc": "2.0", "id": 1, "method": "cks.ext.handshake",
     "params": {"name": "wbs-install-smoke", "version": "1.0.0", "protocol": "CKS-EXT-1",
                "capabilities": ["read_graph", "read_vector"]}},
    {"jsonrpc": "2.0", "id": 2, "method": "cks.host.get_status"},
]
proc = subprocess.run([cks_bin, "ext", "bridge", "--db", db_path],
                      input="\n".join(json.dumps(r) for r in reqs) + "\n",
                      capture_output=True, text=True, check=True)
replies = [json.loads(line) for line in proc.stdout.splitlines() if line.strip()]
assert len(replies) == 2 and replies[0]["result"]["read_only"] is True, replies
open(out_path, "w").write(json.dumps(replies[1]["result"], indent=2) + "\n")
PY
  old_version="$(python3 - "$scratch/$kind/doctor.json" <<'PY'
import json, sys
print(json.load(open(sys.argv[1]))['dataset_version'])
PY
)"
  printf '\nA second committed version for %s.\n' "$kind" >> "$src/README.md"
  git -C "$src" add README.md
  git -C "$src" -c commit.gpgsign=false -c user.name=Codex \
    -c user.email=codex@example.com commit -qm second-fixture
  "$bin_dir/cks" setup --config "$config" --version auto \
    --progress text > "$scratch/$kind/setup-second.log" 2>&1
  "$bin_dir/cks" doctor --src "$src" --dataset "$dataset" \
    > "$scratch/$kind/doctor-second.json"
  "$bin_dir/cks" rollback "$old_version" --config "$config" \
    > "$scratch/$kind/rollback.log" 2>&1
  "$bin_dir/cks" doctor --src "$src" --dataset "$dataset" \
    > "$scratch/$kind/doctor-rollback.json"
  python3 "$repo_root/scripts/wbs-mcp-pin-probe.py" "$bin_dir/cks" \
    "$mcp_config" --once "Where is the committed guide for $kind?" \
    > "$scratch/$kind/mcp-rollback.json"
done

python3 - "$scratch" <<'PY'
import json
from pathlib import Path
import sys
root = Path(sys.argv[1])
for kind in ('empty-go', 'typescript', 'unsupported-python'):
    base = root / kind
    init = json.loads((base / 'init.json').read_text())
    doctor = json.loads((base / 'doctor.json').read_text())
    bridge = json.loads((base / 'bridge.json').read_text())
    mcp = json.loads((base / 'mcp.json').read_text())
    restarted = json.loads((base / 'mcp-restarted.json').read_text())
    second = json.loads((base / 'doctor-second.json').read_text())
    rollback = json.loads((base / 'doctor-rollback.json').read_text())
    rollback_mcp = json.loads((base / 'mcp-rollback.json').read_text())
    assert init['engine'] == 'v2', init
    assert Path(init['source_root']).resolve() == (base / 'src').resolve(), init
    assert doctor['dataset_version'] and doctor['commit'], doctor
    assert bridge['view_gen'] >= 1 and bridge['commit_sha'] == doctor['commit'], (kind, bridge, doctor)
    assert mcp['serviceable'] and mcp['engine'] == 'v2' and mcp['commit'] == doctor['commit'], (kind, mcp, doctor)
    assert 'README.md' in mcp['citation_files'], (kind, mcp)
    assert all('node_modules' not in p for p in mcp['citation_files']), (kind, mcp)
    assert restarted == mcp, (kind, mcp, restarted)
    assert second['dataset_version'] != doctor['dataset_version'] and second['commit'] != doctor['commit'], (kind, second, doctor)
    assert rollback['dataset_version'] == doctor['dataset_version'] and rollback['snapshot_id'] == doctor['snapshot_id'], (kind, rollback, doctor)
    assert rollback['indexed_commit'] == doctor['commit'] and rollback['commit'] == second['commit'], (kind, rollback, doctor, second)
    assert any('different source commit' in issue for issue in rollback['issues']), (kind, rollback)
    assert rollback_mcp['commit'] == doctor['commit'] and rollback_mcp == mcp, (kind, rollback_mcp, mcp)
    if kind == 'typescript':
        assert doctor['shared_code_files'] == 1 and doctor['status'] == 'ready', doctor
        code = json.loads((base / 'mcp-code.json').read_text())
        assert code['commit'] == doctor['commit'], code
        assert 'main.ts' in code['citation_files'], code
    else:
        assert doctor['shared_code_files'] == 0 and doctor['status'] == 'degraded', doctor
print(f'Installation capability smoke reports: {root}')
PY
