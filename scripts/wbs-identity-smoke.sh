#!/usr/bin/env bash
# A3 structural proof: one pinned CKV+CKG build and a semantic projection
# share project, snapshot and dataset coordinates. No real-model claim.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="${KS_IDENTITY_SMOKE_DIR:-$(mktemp -d)}"
src="$scratch/src"
dataset="$scratch/dataset"
mkdir -p "$src"
cp "$repo_root/testdata/wbs-smoke/go.mod" "$repo_root/testdata/wbs-smoke/main.go" \
  "$repo_root/testdata/wbs-smoke/README.md" "$src/"
git -C "$src" init -q
git -C "$src" add .
git -C "$src" -c commit.gpgsign=false -c user.name=Codex \
  -c user.email=codex@example.com commit -qm fixture
"$repo_root/bin/cks" init --engine v2 --src "$src" --dataset "$dataset" \
  --config-out "$scratch/setup.yaml" --embedder hash > "$scratch/init.json"
"$repo_root/bin/cks" setup --config "$scratch/setup.yaml" --version pinned \
  --progress text > "$scratch/setup.log" 2>&1
"$repo_root/bin/cks" doctor --src "$src" --dataset "$dataset" > "$scratch/doctor.json"
python3 - "$dataset/current/dataset-identity.json" "$dataset/current" "$scratch/doctor.json" "$src" <<'PY'
import hashlib, json, pathlib, sqlite3, sys
identity = json.loads(pathlib.Path(sys.argv[1]).read_text())
root = pathlib.Path(sys.argv[2])
doctor = json.loads(pathlib.Path(sys.argv[3]).read_text())
logical_source = str(pathlib.Path(sys.argv[4]).resolve())
assert not (root / '.build-source').exists()
captured = json.loads((root / 'sources' / 'manifest.json').read_text())
assert captured['identity'] == identity['source']
assert captured['files']
for entry in captured['files']:
    blob = (root / 'sources' / 'blobs' / entry['sha256']).read_bytes()
    assert len(blob) == entry['size'] and hashlib.sha256(blob).hexdigest() == entry['sha256']
assert doctor['identity_status'] == 'pinned' and doctor.get('reindex_required', False) is False
assert doctor['project_id'] == identity['source']['project_id']
assert doctor['snapshot_id'] == identity['source']['snapshot_id']
assert doctor['dataset_id'] == identity['dataset_id']
manifest = json.loads((root / 'v2-manifest.json').read_text())
assert manifest['src_root'] == logical_source
assert '.build-source' not in json.dumps(manifest)
assert (root / 'graph_v2.db').is_file()
with sqlite3.connect(root / 'graph_v2.db') as db:
    tables = {row[0] for row in db.execute("SELECT name FROM sqlite_master WHERE type='table'")}
    assert 'v2_nodes' in tables or 'graph_nodes' in tables or 'metadata' in tables
PY
first_blob="$(find "$dataset/current/sources/blobs" -type f | LC_ALL=C sort | head -n 1)"
chmod u+w "$first_blob"
printf 'tampered retained source\n' > "$first_blob"
if "$repo_root/bin/cks" rollback pinned --out "$dataset" > "$scratch/tamper.log" 2>&1; then
  echo "rollback accepted a corrupted retained source blob" >&2
  exit 1
fi
if "$repo_root/bin/cks" doctor --src "$src" --dataset "$dataset" > "$scratch/tampered-doctor.json"; then
  python3 - "$scratch/tampered-doctor.json" <<'PY'
import json, pathlib, sys
report = json.loads(pathlib.Path(sys.argv[1]).read_text())
assert report['status'] == 'degraded'
assert report['identity_status'] == 'invalid' and report['reindex_required'] is True
assert report['issues'] and all('tampered retained source' not in issue for issue in report['issues'])
PY
fi
echo "Pinned three-layer identity smoke passed: $scratch"
