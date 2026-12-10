#!/usr/bin/env python3
"""Small owned-fixture recovery diagnostic for Pure-Go v2; not operating restore/quality approval."""
from pathlib import Path
import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import time

parser = argparse.ArgumentParser()
parser.add_argument("--bin-dir", type=Path, required=True)
parser.add_argument("--scripts", type=Path, default=Path(__file__).resolve().parent)
parser.add_argument("--out", type=Path, required=True)
args = parser.parse_args()

out = args.out
out.mkdir(parents=True, exist_ok=False)
bins = args.bin_dir
scripts = args.scripts
src = out / "src"
src.mkdir()
dataset = out / "dataset"
config = out / "setup.yaml"
env = dict(
    os.environ,
    GIT_AUTHOR_DATE="2026-10-04T00:00:00Z",
    GIT_COMMITTER_DATE="2026-10-04T00:00:00Z",
)
commands = []
runtime_snapshots = []


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def load(path):
    return json.loads(path.read_text())


def run(name, argv, expected=0):
    start = time.monotonic_ns()
    r = subprocess.run([str(a) for a in argv], capture_output=True, text=True, env=env, timeout=120)
    elapsed = time.monotonic_ns() - start
    (out / (name + ".stdout.txt")).write_text(r.stdout)
    (out / (name + ".stderr.txt")).write_text(r.stderr)
    commands.append({"id": name, "argv": [str(a) for a in argv], "exit_code": r.returncode, "elapsed_ns_diagnostic": elapsed})
    (out / "commands.json").write_text(json.dumps(commands, indent=2) + "\n")
    assert r.returncode == expected, (name, r.returncode, r.stderr)
    return r


def snapshot(path):
    values = {}
    runtime = {}
    for f in sorted(path.rglob("*")):
        if f.is_file():
            name = str(f.relative_to(path))
            entry = {"bytes": f.stat().st_size, "sha256": sha(f.read_bytes()), "executable": bool(f.stat().st_mode & 0o111)}
            if name in {"graph_v2.db-wal", "graph_v2.db-shm", "vector/vector.db-wal", "vector/vector.db-shm", "graph/graph.db-wal", "graph/graph.db-shm"}:
                if name.endswith("-wal"):
                    assert entry["bytes"] == 0, "nonempty WAL cannot be excluded"
                runtime[name] = entry
            else:
                values[name] = entry
    runtime_snapshots.append({"path": str(path), "transient_runtime_files": runtime})
    (out / "runtime-sidecar-snapshots.json").write_text(json.dumps(runtime_snapshots, indent=2) + "\n")
    return values


def mcp_config(name, root):
    cfg = out / (name + ".yaml")
    run(
        name + "-config",
        [
            bins / "cks", "mcp", "gen-config",
            "--dataset-dir", root / "current",
            "--graph-path", root / "current/graph_v2.db",
            "--source-root", src,
            "--sanitize-rules", bins / "policies/sanitization_rules.yaml",
            "--out", cfg,
        ],
    )
    return cfg


def capture(name, cfg, version):
    r = run(
        name + "-probe",
        ["python3", str(scripts / "wbs-mcp-pin-probe.py"), str(bins / "cks"), str(cfg), "--once", "Where is the quartz committed guide?"],
    )
    probe = json.loads(r.stdout)
    identity = load(version / "dataset-identity.json")
    manifest = load(version / "v2-manifest.json")
    source = load(version / "sources/manifest.json")
    assert probe["serviceable"] and probe["engine"] == "v2", probe
    assert probe["commit"] == identity["source"]["source_commit"] == manifest["src_commit"], (probe, identity, manifest)
    assert probe["view_gen"] == manifest["view_gen"] and probe["view_gen"] >= 1, (probe, manifest)
    assert "README.md" in probe["citation_files"], probe
    assert any(f["path"] == "README.md" and f["kind"] == "regular" for f in source["files"]), source
    return {
        "dataset_id": identity["dataset_id"],
        "source_commit": identity["source"]["source_commit"],
        "view_gen": manifest["view_gen"],
        "citation_files": probe["citation_files"],
    }


(src / "README.md").write_text("# Guide\nThe quartz committed guide records revision one.\n")
(src / "main.ts").write_text('export function greet(): string { return "hello"; }\n')
run("git-init", ["git", "-C", src, "init", "-q"])
run("git-add", ["git", "-C", src, "add", "."])
run("git-commit", ["git", "-C", src, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "recovery baseline"])
run("init", [bins / "cks", "init", "--engine", "v2", "--src", src, "--dataset", dataset, "--config-out", config, "--embedder", "hash"])
run("baseline", [bins / "cks", "setup", "--config", config, "--version", "baseline"])
old = dataset / "baseline"
oldhash = snapshot(old)
backup = out / "backup/baseline"
shutil.copytree(old, backup)
assert snapshot(backup) == oldhash
cfg = mcp_config("runtime", dataset)
checks = {"baseline": capture("baseline", cfg, old)}
assert snapshot(old) == oldhash

(src / "README.md").write_text("# Guide\nThe quartz committed guide records revision two.\n")
run("second-add", ["git", "-C", src, "add", "README.md"])
run("second-commit", ["git", "-C", src, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "recovery update"])
run("test-gate-failure", [bins / "cks", "setup", "--config", config, "--version", "failed-test", "--gate-test-bin", "/bin/false"], expected=1)
assert os.readlink(dataset / "current") == "baseline" and snapshot(old) == oldhash
assert (dataset / "failed-test/test-gate.json").exists()
assert load(dataset / "failed-test/test-gate.json")["exit_code"] != 0

fake = out / "fail-cks.py"
fake.write_text(
    "#!/usr/bin/env python3\nimport subprocess,sys\nif sys.argv[1:2]==['build']:sys.exit(23)\nsys.exit(subprocess.run(["
    + repr(str(bins / "cks"))
    + ",*sys.argv[1:]]).returncode)\n"
)
fake.chmod(0o755)
run("v2-build-failure", [bins / "cks", "setup", "--config", config, "--version", "failed-build", "--cks-bin", fake], expected=1)
assert os.readlink(dataset / "current") == "baseline" and snapshot(old) == oldhash
assert (dataset / "failed-build").exists()
checks["failed_candidates_preserved"] = True

bad = dataset / "corrupt-target"
shutil.copytree(old, bad)
blob = next((bad / "sources/blobs").iterdir())
blob.chmod(blob.stat().st_mode | 0o200)
blob.write_bytes(blob.read_bytes() + b"synthetic corrupt target")
run("corrupt-target-rollback", [bins / "cks", "rollback", "corrupt-target", "--config", config], expected=1)
assert os.readlink(dataset / "current") == "baseline" and snapshot(old) == oldhash

control = out / "pin-control"
probe_stdout = (out / "pin.stdout.txt").open("w")
probe_stderr = (out / "pin.stderr.txt").open("w")
proc = subprocess.Popen(
    ["python3", str(scripts / "wbs-mcp-pin-probe.py"), str(bins / "cks"), str(cfg), str(control)],
    stdout=probe_stdout, stderr=probe_stderr, env=env,
)
try:
    deadline = time.monotonic() + 25
    while not (control / "ready.json").exists():
        assert proc.poll() is None, "pin probe exited"
        assert time.monotonic() < deadline
        time.sleep(0.05)
    run("updated-build", [bins / "cks", "setup", "--config", config, "--version", "updated"])
    assert os.readlink(dataset / "current") == "updated" and snapshot(old) == oldhash
    (control / "next").write_text("continue\n")
    assert proc.wait(timeout=30) == 0
finally:
    if proc.poll() is None:
        proc.terminate()
        proc.wait(timeout=5)
    probe_stdout.close()
    probe_stderr.close()
assert load(control / "ready.json") == load(control / "after.json")
checks["running_mcp_remains_baseline"] = load(control / "after.json")
checks["updated"] = capture("updated", cfg, dataset / "updated")

run("normal-rollback", [bins / "cks", "rollback", "baseline", "--config", config])
assert os.readlink(dataset / "current") == "baseline"
checks["normal_rollback"] = capture("normal-rollback", cfg, old)
assert snapshot(old) == oldhash

run("reactivate-updated", [bins / "cks", "rollback", "updated", "--config", config])
activeblob = next((dataset / "updated/sources/blobs").iterdir())
activeblob.chmod(activeblob.stat().st_mode | 0o200)
activeblob.write_bytes(activeblob.read_bytes() + b"synthetic corrupt active")
run("corrupt-current-direct-rollback", [bins / "cks", "rollback", "baseline", "--config", config], expected=1)
assert os.readlink(dataset / "current") == "updated"
assert snapshot(old) == oldhash

recovered = out / "restored-dataset"
recovered.mkdir()
shutil.copytree(backup, recovered / "restored")
assert snapshot(recovered / "restored") == oldhash
run("restore-backup", [bins / "cks", "rollback", "restored", "--out", recovered])
assert os.readlink(recovered / "current") == "restored"
recoveredcfg = mcp_config("recovered-runtime", recovered)
checks["restored"] = capture("restored", recoveredcfg, recovered / "restored")
src.rename(out / "source-removed")
checks["without_original_source"] = capture("source-removed", recoveredcfg, recovered / "restored")
assert checks["without_original_source"] == checks["restored"]
assert snapshot(old) == oldhash and snapshot(backup) == oldhash and snapshot(recovered / "restored") == oldhash

checks.update({
    "scope": "small TypeScript/v2/hash recovery wiring with extracted preview binaries; not legacy migration/operating restore/quality approval",
    "original_version_sha_before": oldhash,
    "original_version_sha_after": snapshot(old),
    "backup_sha_after": snapshot(backup),
    "restored_sha_after": snapshot(recovered / "restored"),
    "damaged_root_preserved": dataset.exists(),
    "failed_candidate_dirs_preserved": True,
    "original_source_removed_for_final_replay": True,
    "quality_metrics": None,
    "binary_sha256": {name: sha((bins / name).read_bytes()) for name in ["cks", "ckg", "ckv", "cks-viewer"]},
})
(out / "verification.json").write_text(json.dumps(checks, indent=2) + "\n")
print("candidate failures, pin/update/rollback, corrupt-target rejection, fresh-root backup restore and source-absent replay verified")
