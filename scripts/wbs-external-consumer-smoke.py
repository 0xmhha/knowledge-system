#!/usr/bin/env python3
"""Compile a separate public Go consumer and exercise extracted Pure-Go v2 installs.

Uses owned structural fixtures, never N11 gold/FINAL or a production model.
Requires wbs-package-smoke.sh output. No source upload or release approval.
"""
import argparse
import copy
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[1]


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def load(path):
    return json.loads(path.read_bytes())


def parse_workspace_commit(ckx1: str) -> str:
    for line in ckx1.splitlines():
        if line.startswith("commit_sha\t"):
            return line.split("\t", 1)[1].strip()
    return ""


def parse_workspace_view_gen(ckx1: str) -> int:
    m = re.search(r"\bview_gen=(\d+)", ckx1)
    return int(m.group(1)) if m else 0


def make_sample_v1_pack(commit_hash: str) -> dict:
    # Build a synthetic v1 EvidencePack with valid canonical SHA-256 integrity
    # strictly for testing offline negative-control tampering checks.
    cit = {
        "file": "README.md",
        "start_line": 1,
        "end_line": 2,
        "symbol_id": "doc:README.md",
        "commit_hash": commit_hash,
        "origin_id": "repo",
    }
    pack = {
        "schema_version": 1,
        "query": "Where is the committed guide?",
        "intent": "locate",
        "citations": [cit],
        "bodies": [{"citation": cit, "text": "# Guide\n"}],
        "instructions": [],
        "metadata": {
            "source_commit": commit_hash,
            "integrity_hash_algo": "sha256",
        },
    }
    canonical = json.dumps(pack, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()
    pack["metadata"]["integrity_hash"] = sha(canonical)
    return pack


def make_sample_v2_pack(identity: dict, version_dir: Path) -> dict:
    source_manifest = load(version_dir / "sources/manifest.json")
    entry = next(f for f in source_manifest["files"] if f["kind"] == "regular")
    raw = (version_dir / "sources/blobs" / entry["sha256"]).read_bytes()
    lines = raw.splitlines(keepends=True)
    span = b"".join(lines[:1])
    cit = {
        "project_id": identity["source"]["project_id"],
        "dataset_id": identity["dataset_id"],
        "snapshot_id": identity["source"]["snapshot_id"],
        "source_mode": identity["source"]["source_mode"],
        "base_commit": identity["source"]["source_commit"],
        "origin_id": entry["origin_id"],
        "file": entry["path"],
        "start_line": 1,
        "end_line": 1,
        "file_sha256": entry["sha256"],
        "content_sha256": sha(span),
    }
    pack = {
        "format_version": 2,
        "coordinates": {
            "project_id": identity["source"]["project_id"],
            "dataset_id": identity["dataset_id"],
            "snapshot_id": identity["source"]["snapshot_id"],
            "source_mode": identity["source"]["source_mode"],
            "base_commit": identity["source"]["source_commit"],
        },
        "evidence_state": "complete",
        "citations": [cit],
        "bodies": [{"citation": copy.deepcopy(cit), "text": span.decode()}],
        "metadata": {
            "integrity_hash_algo": "sha256-v2",
        },
    }
    canonical = json.dumps(pack, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()
    pack["metadata"]["integrity_hash"] = sha(canonical)
    return pack


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--repo", type=Path, default=ROOT, help="source checkout used to build the archive")
    p.add_argument("--package-root", type=Path, required=True)
    p.add_argument("--out-dir", type=Path, required=True)
    p.add_argument("--expect-os", choices=["linux", "darwin"])
    p.add_argument("--expect-arch", choices=["amd64", "arm64"])
    p.add_argument("--allow-dirty", action="store_true", help="allow dirty preview checkout during local testing")
    a = p.parse_args()
    allow_dirty = a.allow_dirty or os.environ.get("KS_PACKAGE_ALLOW_DIRTY") == "1"
    repo, package, out = a.repo.resolve(), a.package_root.resolve(), a.out_dir.resolve()
    host_os = platform.system().lower()
    host_arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine().lower(), platform.machine().lower())
    if (a.expect_os and host_os != a.expect_os) or (a.expect_arch and host_arch != a.expect_arch):
        raise ValueError("caller host does not match expected platform")
    commit = subprocess.check_output(["git", "-C", str(repo), "rev-parse", "HEAD"], text=True).strip()
    dirty = bool(subprocess.check_output(["git", "-C", str(repo), "status", "--porcelain"], text=True).strip())
    if dirty and not allow_dirty:
        raise ValueError("source checkout must be clean")
    receipt = load(package / "package.json")
    archive = Path(receipt["archive"])
    if sha(archive.read_bytes()) != receipt["sha256"]:
        raise ValueError("archive hash mismatch")
    stages = list((package / "unpacked").iterdir())
    if len(stages) != 1 or not stages[0].is_dir():
        raise ValueError("expected one extracted package")
    stage = stages[0]
    manifest = load(stage / "manifest.json")
    if manifest["commit"] != commit or (not allow_dirty and manifest["dirty"]) or manifest["host_os"] != host_os or manifest["host_arch"] != host_arch:
        raise ValueError("clean native package/source identity mismatch")
    hashes = {name: sha((stage / name).read_bytes()) for name in ("cks", "ckg", "ckv", "cks-viewer")}
    if any(hashes[name] != manifest["binaries"][name]["sha256"] for name in hashes):
        raise ValueError("extracted binary hash mismatch")
    out.mkdir(parents=True, exist_ok=False)
    commands = []
    env = dict(os.environ, CGO_ENABLED="0", GOPROXY="off", GOSUMDB="off", GOTOOLCHAIN="local")

    def write(path, value):
        path.write_text(json.dumps(value, indent=2, ensure_ascii=False) + "\n")

    def run(name, args, cwd=None, expected=0):
        begin = time.monotonic_ns()
        r = subprocess.run([str(x) for x in args], cwd=cwd, env=env, capture_output=True, timeout=180)
        (out / (name + ".stdout.txt")).write_bytes(r.stdout)
        (out / (name + ".stderr.txt")).write_bytes(r.stderr)
        commands.append({"id": name, "argv": [str(x) for x in args], "exit_code": r.returncode, "elapsed_ns_diagnostic_only": time.monotonic_ns() - begin})
        write(out / "commands.json", commands)
        if r.returncode != expected:
            raise RuntimeError(f"{name}: exit {r.returncode}, expected {expected}; see saved stderr")
        return r.stdout

    module = out / "consumer-module"
    module.mkdir()
    (module / "go.mod").write_text(
        "module example.invalid/external-knowledge-consumer\n\ngo 1.25.13\n\n"
        "require github.com/0xmhha/knowledge-system v0.0.0\n\n"
        "replace github.com/0xmhha/knowledge-system => " + json.dumps(str(repo)) + "\n"
    )
    template = ROOT / "scripts/testdata/external-consumer/main.go.txt"
    (module / "main.go").write_bytes(template.read_bytes())
    run("consumer-build", ["go", "build", "-mod=mod", "-o", module / "consumer", "."], cwd=module)
    run("consumer-build-info", ["go", "version", "-m", module / "consumer"])
    gomod = run("consumer-gomod", ["go", "env", "GOMOD"], cwd=module).decode().strip()
    if Path(gomod) != module / "go.mod":
        raise ValueError("consumer did not compile in its separate module")
    if b"/internal/" in template.read_bytes():
        raise ValueError("consumer must use public package imports only")

    summaries = []
    for kind in ("empty-go", "typescript", "unsupported-python"):
        base = package / "installs" / kind
        doctor = load(base / "doctor-rollback.json")
        calls = []
        for number in (1, 2):
            raw = run(f"consumer-{kind}-{number}", [module / "consumer", "--binary", stage / "cks", "--config", base / "mcp.yaml"])
            resp = json.loads(raw)
            calls.append(resp)
            if resp["context"].get("engine") != "v2" or resp["search"].get("engine") != "v2":
                raise ValueError("consumer did not receive v2 engine payload")
            ws_commit = parse_workspace_commit(resp["workspace"].get("ckx1", ""))
            if ws_commit != doctor["indexed_commit"]:
                raise ValueError(f"consumer commit mismatch: {ws_commit} != {doctor['indexed_commit']}")
            if not resp["search"].get("hits"):
                raise ValueError("consumer search returned no hits")
        if calls[0] != calls[1]:
            raise ValueError("consumer restart changed deterministic v2 response")
        summaries.append({
            "project": kind,
            "format": "v2",
            "restart_calls": 2,
            "hits": len(calls[0]["search"]["hits"]),
            "commit": doctor["indexed_commit"],
        })

    # Offline public contract negative controls for EvidencePack (v1) and EvidencePackV2 (v2).
    sample_v1 = make_sample_v1_pack(summaries[0]["commit"])
    bad_v1_integrity = copy.deepcopy(sample_v1)
    bad_v1_integrity["metadata"]["integrity_hash"] = "0" * 64
    write(out / "bad-legacy-integrity.json", bad_v1_integrity)
    run("reject-legacy-integrity", [module / "consumer", "--format", "v1", "--pack-file", out / "bad-legacy-integrity.json"], expected=1)
    bad_v1_coord = copy.deepcopy(sample_v1)
    bad_v1_coord["citations"][0]["start_line"] = 0
    write(out / "bad-legacy-coordinate.json", bad_v1_coord)
    run("reject-legacy-coordinate", [module / "consumer", "--format", "v1", "--pack-file", out / "bad-legacy-coordinate.json"], expected=1)

    src = out / "pinned-source"
    src.mkdir()
    (src / "go.mod").write_text("module example.invalid/nativewire\n\ngo 1.25.13\n")
    (src / "README.md").write_text("# Native consumer guide\nWireAlpha is the fixture function.\n")
    (src / "main.go").write_text("package nativewire\n\nfunc WireAlpha() {}\n")
    run("pinned-git-init", ["git", "init", "-q", src])
    run("pinned-git-add", ["git", "-C", src, "add", "."])
    run("pinned-git-commit", ["git", "-C", src, "-c", "commit.gpgsign=false", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "structural consumer fixture"])
    dataset = out / "pinned-dataset"
    run("pinned-setup", [stage / "cks", "setup", "--engine", "v2", "--src", src, "--out", dataset, "--version", "v2", "--project-id", "external-consumer", "--embedder", "hash"])
    config = out / "pinned-mcp.yaml"
    run("pinned-config", [stage / "cks", "mcp", "gen-config", "--dataset-dir", dataset / "current", "--graph-path", dataset / "current/graph_v2.db", "--source-root", src, "--sanitize-rules", stage / "policies/sanitization_rules.yaml", "--out", config])
    before = hashes.copy()
    raw = run("consumer-pinned-v2", [module / "consumer", "--binary", stage / "cks", "--config", config, "--format", "v2", "--prompt", "Where is WireAlpha implemented?"])
    pinned_resp = json.loads(raw)
    if pinned_resp["context"].get("engine") != "v2" or not any(s.get("Name") == "WireAlpha" for s in (pinned_resp["context"].get("core_symbols") or [])):
        raise ValueError("pinned v2 consumer did not resolve WireAlpha")
    v2_identity = load(dataset / "current/dataset-identity.json")
    sample_v2 = make_sample_v2_pack(v2_identity, dataset / "current")
    write(out / "valid-v2-pack.json", sample_v2)
    run("accept-v2-pack", [module / "consumer", "--format", "v2", "--pack-file", out / "valid-v2-pack.json"], expected=0)
    bad_v2_coord = copy.deepcopy(sample_v2)
    bad_v2_coord["coordinates"]["dataset_id"] = "0" * 64
    write(out / "bad-v2-coordinate.json", bad_v2_coord)
    run("reject-v2-coordinate", [module / "consumer", "--pack-file", out / "bad-v2-coordinate.json", "--format", "v2"], expected=1)
    bad_v2_body = copy.deepcopy(sample_v2)
    bad_v2_body["bodies"][0]["citation"]["file"] = "other.go"
    write(out / "bad-v2-uncited-body.json", bad_v2_body)
    run("reject-v2-uncited-body", [module / "consumer", "--pack-file", out / "bad-v2-uncited-body.json", "--format", "v2"], expected=1)

    if before != {name: sha((stage / name).read_bytes()) for name in before}:
        raise ValueError("package binary changed during consumer calls")
    write(out / "summary.json", {
        "schema_version": 2,
        "status": "structural_consumer_controls_passed",
        "source_commit": commit,
        "host_os": host_os,
        "host_arch": host_arch,
        "kernel": platform.release(),
        "go_version": subprocess.check_output(["go", "version"], text=True).strip(),
        "source_checkout_clean": not dirty,
        "archive_sha256": receipt["sha256"],
        "binary_sha256": hashes,
        "external_gomod": gomod,
        "consumer_template_sha256": sha(template.read_bytes()),
        "projects": summaries,
        "pinned_v2_view_gen": parse_workspace_view_gen(pinned_resp["workspace"].get("ckx1", "")),
        "negative_controls": 4,
        "real_model_calls": 0,
        "release_approved": False,
        "limits": [
            "owned mock/hash fixtures, local replaced Go module, no independent consumer owner",
            "binary upgrade from deployed production version not exercised",
            "timings diagnostic only; no latency or retrieval quality verdict",
        ],
    })
    print("External public-module consumer: PASS; 6 project calls, 1 pinned v2 call, 4 negative controls")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, RuntimeError, OSError, KeyError, subprocess.SubprocessError) as e:
        print("external consumer smoke: " + str(e), file=sys.stderr)
        sys.exit(1)
