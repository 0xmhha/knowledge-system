#!/usr/bin/env bash
# Exercise the current-host archive's extracted binaries and policy on three
# independent repositories. Requires the host's Go/Git toolchain; not an OS
# compatibility or third-party-license certification.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="${KS_PACKAGE_SMOKE_DIR:-$(mktemp -d)}"
mkdir -p "$scratch"
if [[ "${KS_PACKAGE_ALLOW_DIRTY:-0}" == 1 ]]; then
  python3 "$repo_root/scripts/package-host.py" --out-dir "$scratch/dist" --allow-dirty \
    > "$scratch/package.json"
else
  python3 "$repo_root/scripts/package-host.py" --out-dir "$scratch/dist" \
    > "$scratch/package.json"
fi
stage="$(KS_PACKAGE_REPO_ROOT="$repo_root" python3 - "$scratch/package.json" "$scratch/unpacked" <<'PY'
import hashlib
import json
from pathlib import Path
import sys
import tarfile
package = json.loads(Path(sys.argv[1]).read_text())
archive = Path(package['archive'])
assert hashlib.sha256(archive.read_bytes()).hexdigest() == package['sha256']
root = Path(sys.argv[2])
root.mkdir(parents=True)
with tarfile.open(archive, 'r:gz') as tar:
    names = tar.getnames()
    assert names and len({Path(name).parts[0] for name in names}) == 1, names
    assert all('..' not in Path(name).parts for name in names), names
    tar.extractall(root)
stage = root / Path(names[0]).parts[0]
manifest = json.loads((stage / 'manifest.json').read_text())
assert manifest['scope'] == 'host-preview' and manifest['third_party_license_review'] == 'pending'
for name in ('ckg', 'ckv', 'cks', 'cks-viewer'):
    binary = stage / name
    assert binary.is_file() and binary.stat().st_mode & 0o111, name
    assert hashlib.sha256(binary.read_bytes()).hexdigest() == manifest['binaries'][name]['sha256'], name
for name in ('LICENSE', 'INSTALLATION.md', 'modules.txt', 'policies/sanitization_rules.yaml', 'third-party-licenses.json'):
    assert (stage / name).is_file(), name
assert manifest['installation_guide']['source'] == 'docs/INSTALLATION.md'
assert hashlib.sha256((stage / 'INSTALLATION.md').read_bytes()).hexdigest() == manifest['installation_guide']['sha256']
repo_root = Path(__import__('os').environ['KS_PACKAGE_REPO_ROOT'])
assert (stage / 'INSTALLATION.md').read_bytes() == (repo_root / 'docs/INSTALLATION.md').read_bytes()
assert (stage / 'policies/sanitization_rules.yaml').read_bytes() == (repo_root / 'configs/sanitization_rules.yaml').read_bytes()
inventory = json.loads((stage / 'third-party-licenses.json').read_text())
assert inventory['modules'] and manifest['third_party_license_inventory']['module_count'] == len(inventory['modules'])
assert manifest['third_party_license_inventory']['missing_license_count'] == 0
assert all(module['license_files'] for module in inventory['modules'])
assets = inventory['vendored_assets']
source_assets = set()
notice_assets = {'go-toolchain-runtime-and-vendor-notices'}
names = [asset['asset'] for asset in assets]
assert len(set(names)) == len(names) and source_assets | notice_assets <= set(names)
assert manifest['third_party_license_inventory']['vendored_asset_count'] == len(assets)
assert manifest['third_party_license_inventory']['missing_vendored_license_count'] == 0
for asset in assets:
    assert asset['license_files']
    if asset['asset'] in source_assets:
        assert asset['source_files']
    else:
        assert asset.get('notice_scope'), asset
        assert asset['source_files'] == [], asset
    for notice in asset['license_files']:
        assert hashlib.sha256((stage / notice['path']).read_bytes()).hexdigest() == notice['sha256']
print(stage)
PY
)"
KS_BIN_DIR="$stage" KS_SANITIZE_RULES="$stage/policies/sanitization_rules.yaml" \
  KS_INSTALL_SMOKE_DIR="$scratch/installs" "$repo_root/scripts/wbs-install-smoke.sh"
printf 'Current-host archive smoke: %s\n' "$stage"
