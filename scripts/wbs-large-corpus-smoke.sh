#!/usr/bin/env bash
# Pure-Go v2 structural determinism across repeated builds on a multi-concept corpus.
set -euo pipefail
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="${KS_LARGE_CORPUS_DIR:-$(mktemp -d)}"
src="$scratch/src"
dataset="$scratch/dataset"
mkdir -p "$src"
cp "$repo_root/testdata/wbs-smoke/go.mod" "$repo_root/testdata/wbs-smoke/main.go" "$src/"
python3 - "$src" <<'PY'
from pathlib import Path
import sys
src = Path(sys.argv[1])
concepts = []
readme = ['# Large corpus fixture', '']
for idx in range(200):
    slug = f'concept-{idx:03d}'
    concepts.append(
        f'  - id: {slug}\n'
        f'    term_en: Term {idx:03d}\n'
        f'    term_ko: 용어 {idx:03d}\n'
        f'    definition: Deterministic fixture definition {idx:03d}.\n'
        f'    anchors: []\n'
    )
    readme.append(f'Section {idx:03d} documents Term {idx:03d} behavior.')
(src / 'README.md').write_text('\n'.join(readme) + '\n', encoding='utf-8')
(src / 'ontology.yaml').write_text(
    'version: 1\n'
    'domain: corpus-fixture\n'
    'concepts:\n' + ''.join(concepts),
    encoding='utf-8',
)
PY
git -C "$src" init -q
git -C "$src" add .
git -C "$src" -c commit.gpgsign=false -c user.name=Codex \
  -c user.email=codex@example.com commit -qm fixture
for version in large-a large-b; do
  "$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$dataset" --embedder hash \
    --version "$version" --progress text > "$scratch/$version.log" 2>&1
  "$repo_root/bin/cks" ontology verify --pack "$src/ontology.yaml" > "$scratch/$version-verify.json"
  "$repo_root/bin/cks" ontology load --db "$dataset/$version/graph_v2.db" --pack "$src/ontology.yaml" > "$scratch/$version-load.json"
done
python3 - "$dataset" <<'PY'
import json
from pathlib import Path
import sys
root = Path(sys.argv[1])
a = json.loads((root / 'large-a' / 'v2-manifest.json').read_text())
b = json.loads((root / 'large-b' / 'v2-manifest.json').read_text())
assert a['src_root'] == b['src_root'], (a, b)
print(f'Large corpus v2 build verified: {root}')
PY
