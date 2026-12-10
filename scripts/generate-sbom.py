#!/usr/bin/env python3
"""Generate a CycloneDX 1.5 JSON SBOM for the Pure-Go root module (TS-26).

Runs `go list -m -json all` with CGO_ENABLED=0 and GOWORK=off using Python
stdlib only, asserts that zero banned CGO/isolated modules are present in the
root module dependency graph, and emits a deterministic CycloneDX 1.5 JSON
SBOM.
"""

from __future__ import annotations

import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import uuid

ROOT = Path(__file__).resolve().parents[1]

# Banned CGO or isolated-submodule dependencies that must never appear in the
# Pure-Go root module build graph (AF-03, AF-08, TS-26).
BANNED_CGO_MARKERS = (
    "mattn/go-sqlite3",
    "sqlite-vec-go-bindings",
    "go-tree-sitter",
    "pgx/v5",
    "onnxruntime_go",
)


def is_banned_module(module_path: str) -> str | None:
    """Return the matched banned marker if module_path is a forbidden CGO module."""
    low = module_path.strip().lower()
    for marker in BANNED_CGO_MARKERS:
        if marker in low:
            return marker
    if low == "tokenizers" or low.endswith("/tokenizers") or "/tokenizers/" in low:
        return "tokenizers"
    return None


def load_go_modules(root: Path) -> list[dict]:
    """Run `go list -m -json all` in root and decode the concatenated JSON objects."""
    env = os.environ.copy()
    env["GOWORK"] = "off"
    env["CGO_ENABLED"] = "0"
    proc = subprocess.run(
        ["go", "list", "-m", "-json", "all"],
        cwd=root,
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"go list -m -json all failed ({proc.returncode}): {proc.stderr.strip()}")

    decoder = json.JSONDecoder()
    raw = proc.stdout
    idx = 0
    length = len(raw)
    modules: list[dict] = []
    while idx < length:
        while idx < length and raw[idx].isspace():
            idx += 1
        if idx >= length:
            break
        obj, next_idx = decoder.raw_decode(raw, idx)
        modules.append(obj)
        idx = next_idx
    return modules


def make_purl(path: str, version: str) -> str:
    if version:
        return f"pkg:golang/{path}@{version}"
    return f"pkg:golang/{path}"


def make_bom_ref(path: str, version: str) -> str:
    return make_purl(path, version)


def build_cyclonedx_sbom(modules: list[dict]) -> tuple[dict, list[str]]:
    """Construct a CycloneDX 1.5 SBOM dictionary and collect any banned modules."""
    banned_hits: list[str] = []
    main_mod: dict | None = None
    deps: list[dict] = []

    for mod in modules:
        path = str(mod.get("Path", "")).strip()
        if not path:
            continue
        marker = is_banned_module(path)
        if marker is not None:
            banned_hits.append(f"{path} (matched banned module {marker!r})")
        replace = mod.get("Replace")
        if isinstance(replace, dict):
            rpath = str(replace.get("Path", "")).strip()
            if rpath:
                rmarker = is_banned_module(rpath)
                if rmarker is not None:
                    banned_hits.append(f"{rpath} via replace for {path} (matched {rmarker!r})")
        if mod.get("Main"):
            main_mod = mod
        else:
            deps.append(mod)

    if main_mod is None:
        raise RuntimeError("no main Go module found in `go list -m -json all` output")

    main_path = str(main_mod["Path"])
    main_version = str(main_mod.get("Version") or "0.0.0-dev")
    main_ref = make_bom_ref(main_path, main_version)

    components: list[dict] = []
    direct_refs: list[str] = []
    all_refs: list[str] = []

    for mod in sorted(deps, key=lambda m: str(m.get("Path", ""))):
        eff = mod.get("Replace") if isinstance(mod.get("Replace"), dict) else mod
        path = str(eff.get("Path") or mod.get("Path") or "")
        version = str(eff.get("Version") or mod.get("Version") or "v0.0.0")
        ref = make_bom_ref(path, version)
        indirect = bool(mod.get("Indirect", False))
        props = [
            {"name": "go:module", "value": str(mod.get("Path", path))},
            {"name": "go:indirect", "value": "true" if indirect else "false"},
        ]
        if isinstance(mod.get("Replace"), dict):
            props.append({"name": "go:replaced", "value": path})
        comp = {
            "type": "library",
            "bom-ref": ref,
            "name": path,
            "version": version,
            "purl": make_purl(path, version),
            "scope": "required",
            "properties": props,
        }
        components.append(comp)
        all_refs.append(ref)
        if not indirect:
            direct_refs.append(ref)

    serial_seed = hashlib.sha256(
        "\n".join([main_ref, *all_refs]).encode("utf-8")
    ).hexdigest()[:32]
    serial_uuid = str(uuid.UUID(serial_seed))

    dependencies = [{"ref": main_ref, "dependsOn": direct_refs}]
    for ref in all_refs:
        dependencies.append({"ref": ref, "dependsOn": []})

    sbom = {
        "$schema": "http://cyclonedx.org/schema/bom-1.5.schema.json",
        "bomFormat": "CycloneDX",
        "specVersion": "1.5",
        "serialNumber": f"urn:uuid:{serial_uuid}",
        "version": 1,
        "metadata": {
            "timestamp": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "tools": {
                "components": [
                    {
                        "type": "application",
                        "name": "knowledge-system-generate-sbom",
                        "version": "1.0.0",
                    }
                ]
            },
            "component": {
                "type": "application",
                "bom-ref": main_ref,
                "name": main_path,
                "version": main_version,
                "purl": make_purl(main_path, main_version),
                "properties": [
                    {"name": "go:cgo_enabled", "value": "0"},
                ],
            },
        },
        "components": components,
        "dependencies": dependencies,
    }
    return sbom, banned_hits


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=ROOT, help="Go module root directory")
    parser.add_argument("--out", "-o", default="-", help="Output SBOM path, or '-' for stdout")
    args = parser.parse_args()

    modules = load_go_modules(args.root)
    sbom, banned_hits = build_cyclonedx_sbom(modules)
    if banned_hits:
        print(
            "generate-sbom: FAIL: banned CGO/isolated modules found in root module graph:\n  - "
            + "\n  - ".join(banned_hits),
            file=sys.stderr,
        )
        return 1

    rendered = json.dumps(sbom, indent=2) + "\n"
    if args.out == "-":
        sys.stdout.write(rendered)
    else:
        out_path = Path(args.out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(rendered, encoding="utf-8")
        print(
            f"sbom: OK ({len(sbom['components'])} Pure-Go modules, 0 banned CGO deps) -> {out_path}",
            file=sys.stderr,
        )
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (RuntimeError, OSError, json.JSONDecodeError) as exc:
        print(f"generate-sbom: FAIL: {exc}", file=sys.stderr)
        sys.exit(1)
