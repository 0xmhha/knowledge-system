#!/usr/bin/env python3
"""Refuse completion without committed evidence, checks and a verified source binding.

Checks documentary/evidence consistency, not the truth of human judgments.
Historical evidence is checked at its recorded revision, never rewritten to
pretend it was produced by the current code.
"""
import argparse
import functools
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
SPEC = "docs/spec-driven/REFACTORING-EXECUTION-SPEC.md"
LIST = "docs/spec-driven/REFACTORING-REMAINING-WORKLIST.md"
RETIRED = "docs/spec-driven/REFACTORING-RETIRED-DOCUMENTS.json"
# A ledger string that is a whole repository path; prose mentioning a path is not matched.
LEDGER_PATH = re.compile(r'"((?:docs|system|scripts)/[^"\s]+\.(?:md|json|yaml|py))"')


def require(condition, message):
    if not condition:
        raise ValueError(message)


def sha(data):
    return hashlib.sha256(data).hexdigest()


@functools.lru_cache(maxsize=None)
def recorded(revision, path):
    require(not Path(path).is_absolute() and ".." not in Path(path).parts,
            f"invalid evidence path: {path}")
    return subprocess.check_output(["git", "show", f"{revision}:{path}"], cwd=ROOT,
                                   stderr=subprocess.DEVNULL)


def verify_manifest(task):
    revision, path = task.get("evidence_revision"), task.get("manifest")
    require(revision and path, f"{task['id']}: no committed completion evidence")
    manifest = json.loads(recorded(revision, path))
    parent = str(Path(path).parent)
    if task["id"] == "N-01":
        bindings = [(row["path"], row["sha256"]) for row in manifest["reports"]]
        bindings += [(f"{parent}/{row['path']}", row["sha256"]) for row in manifest["files"]]
        trace = json.loads(recorded(revision, f"{parent}/recovered-source-and-trace.json"))
        require(trace["N01_document_recovery_complete"], "N-01: recovery not complete")
    else:
        require(manifest["status"] == task["id"].replace("-", "") + "_acceptance_verified",
                f"{task['id']}: acceptance not verified")
        bindings = list(manifest["reports_sha256"].items())
        bindings += [(f"{parent}/{p}", digest) for p, digest in manifest["evidence_sha256"].items()]
        bindings += list(manifest["changed_source_sha256"].items())
        # Preserve the full acceptance set of the completed specification.
        historic = recorded(revision, SPEC).decode()
        prefix = task["id"].replace("-", "")
        required = set(re.findall(r"\[[ x]\] (" + prefix + r"-[A-Z])\b", historic))
        require(required and required == set(task.get("required_checks", [])),
                f"{task['id']}: required checks omitted from progress record")
        live = (ROOT / SPEC).read_text()
        present = set(re.findall(r"\[[ x]\] (" + prefix + r"-[A-Z])\b", live))
        checked = set(re.findall(r"\[x\] (" + prefix + r"-[A-Z])\b", live))
        require(present == required and checked == required,
                f"{task['id']}: acceptance checkbox is incomplete or changed")
    for artifact, digest in bindings:
        require(sha(recorded(revision, artifact)) == digest,
                f"{task['id']}: committed artifact missing or changed: {artifact}")


@functools.lru_cache(maxsize=None)
def verify_partial_manifest(revision, path):
    manifest = json.loads(recorded(revision, path))
    parent = str(Path(path).parent)
    bindings = list(manifest["reports_sha256"].items())
    bindings += [(f"{parent}/{p}", digest) for p, digest in manifest["evidence_sha256"].items()]
    bindings += list(manifest["changed_source_sha256"].items())
    require(SPEC in manifest["reports_sha256"] and bool(manifest["evidence_sha256"]),
            "partial evidence must bind specification and execution artifacts")
    for artifact, digest in bindings:
        require(sha(recorded(revision, artifact)) == digest,
                f"partial committed artifact missing or changed: {artifact}")
    return manifest


def verify_partial_checks(task, live_spec):
    prefix = task["id"].replace("-", "")
    checked = set(re.findall(r"\[x\] (" + prefix + r"-[A-Z])\b", live_spec))
    records = task.get("verified_checks", [])
    require(isinstance(records, list) and all(isinstance(row, dict) for row in records),
            f"{task['id']}: invalid partial check records")
    ids = [row.get("check") for row in records]
    require(all(isinstance(check, str) and re.fullmatch(prefix + r"-[A-Z]", check) for check in ids)
            and len(set(ids)) == len(ids), f"{task['id']}: invalid or duplicate partial check")
    require(set(ids) == checked, f"{task['id']}: checked partial conditions lack evidence or disagree with ledger")
    for row in records:
        revision, path = row.get("evidence_revision"), row.get("manifest")
        ref = row.get("evidence_ref")
        require(revision and path and isinstance(row.get("scope"), str) and row["scope"].strip()
                and isinstance(ref, str) and ref,
                f"{row['check']}: partial evidence binding/scope missing")
        require(task.get(ref + "_evidence_revision") == revision and task.get(ref + "_manifest") == path,
                f"{row['check']}: partial evidence reference disagrees with task")
        require(isinstance(row.get("ledger_fields", {}), dict), f"{row['check']}: invalid ledger constraints")
        for field, value in row.get("ledger_fields", {}).items():
            require(field in task and task[field] == value,
                    f"{row['check']}: partial ledger field disagrees: {field}")
        verify_partial_manifest(revision, path)
        historic = recorded(revision, SPEC).decode()
        require(re.search(r"\[x\] " + re.escape(row["check"]) + r"\b", historic) is not None,
                f"{row['check']}: not checked in bound historical specification")
    return len(records)


def verify_ontology_progress(ledger, worklist, live_spec, allowed, original_remaining):
    partial = 0
    ontology = ledger.get("ontology_tasks", [])
    require(bool(ontology) == bool(re.search(r"^\| O-\d\d \|", worklist, re.M)),
            "ontology worklist lacks a matching progress record")
    if ontology:
        require([t["id"] for t in ontology] == [f"O-{i:02d}" for i in range(1, 5)],
                "missing, reordered or duplicate ontology task")
        require(all(t["state"] in allowed for t in ontology), "unrecognized ontology state")
        odone = {t["id"] for t in ontology if t["state"] == "complete"}
        orows = re.findall(r"^\| (O-\d\d) \| ([^|]+) \|", worklist, re.M)
        ochecked = {i for i, s in orows if s.strip().lstrip("*").startswith("완료")}
        require(len(orows) == 4 and ochecked == odone, "ontology completion disagrees with ledger")
        for task in ontology:
            if task["state"] == "complete":
                verify_manifest(task)
            else:
                partial += verify_partial_checks(task, live_spec)
        oremaining = [t["id"] for t in ontology if t["state"] != "complete"]
        require(ledger.get("ontology_next_task") in oremaining if oremaining else
                ledger.get("ontology_next_task") is None, "ontology next task disagrees")
        require(f"{len(odone)}/4" in worklist, "ontology progress count drifted")
        print(f"ontology progress: PASS {len(odone)}/4 complete; {len(oremaining)} remaining; "
              f"next {ledger.get('ontology_next_task')}; total remaining {original_remaining+len(oremaining)}")
    return partial


def verify_source_binding(active):
    """Check the active source binding and return its bound source digests.

    Without "source_revision" the binding must match the live tree. With it,
    the binding is checked at that commit, which must be an ancestor of HEAD:
    the binding then records what was verified there, and later code changes
    do not invalidate it.
    """
    manifest = json.loads(recorded(active["revision"], active["manifest"]))
    sources = manifest["source_sha256"]
    revision = active.get("source_revision")
    if revision is None:
        def content(path):
            return (ROOT / path).read_bytes() if (ROOT / path).is_file() else None
        inventory = subprocess.check_output(["git", "ls-files", "--cached", "--others", "--exclude-standard", "*.go"],
                                            cwd=ROOT, text=True)
        place = "current"
    else:
        require(subprocess.run(["git", "merge-base", "--is-ancestor", revision, "HEAD"], cwd=ROOT,
                               capture_output=True).returncode == 0,
                f"source binding revision {revision} is not an ancestor of HEAD")

        def content(path):
            try:
                return recorded(revision, path)
            except subprocess.CalledProcessError:
                return None
        inventory = subprocess.check_output(["git", "ls-tree", "-r", "--name-only", revision], cwd=ROOT, text=True)
        place = revision
    for path, digest in {**sources, **manifest["approved_input_sha256"]}.items():
        data = content(path)
        require(data is not None and sha(data) == digest, f"unverified {place} source/input change: {path}")
    bound = {p for p in inventory.splitlines() if p.startswith(("cmd/", "internal/", "pkg/")) and p.endswith(".go")}
    require(bound == {p for p in sources if p.endswith(".go")}, "source inventory changed without new binding")
    return sources


def verify_cited_paths(ledger_text, retired):
    """Every path the ledger cites exists now, or is a retired document readable at its recorded revision.

    Completion rows keep pointing at documents a later cleanup removed; the
    retired index says where they still are instead of rewriting the ledger."""
    retired_sources = {path: (retired["read_from"], digest) for path, digest in retired["documents"].items()}
    for batch in retired.get("retired_batches", []):
        batch_rev = batch["read_from"]
        for path, digest in batch["documents"].items():
            require(path not in retired_sources, f"duplicate retired path across batches: {path}")
            retired_sources[path] = (batch_rev, digest)

    cited = set(LEDGER_PATH.findall(ledger_text))
    for path in sorted(cited):
        if path in retired_sources:
            rev, digest = retired_sources[path]
            require(not (ROOT / path).exists(), f"retired document is back in the tree: {path}")
            require(sha(recorded(rev, path)) == digest,
                    f"retired document does not match its recorded SHA-256: {path}")
        else:
            require((ROOT / path).exists(), f"ledger cites a missing path: {path}")
    require(set(retired_sources) <= cited, "retired index lists a document the ledger does not cite")
    return len(cited)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ledger", type=Path, default=ROOT / "docs/spec-driven/REFACTORING-PROGRESS.json")
    args = parser.parse_args()
    ledger = json.loads(args.ledger.read_text())
    tasks = ledger["tasks"]
    require([t["id"] for t in tasks] == [f"N-{i:02d}" for i in range(1, 19)], "missing, reordered or duplicate task")
    allowed = {"pending", "design", "reproduced", "implemented", "verifying", "waiting", "conditional", "complete"}
    require(all(t["state"] in allowed for t in tasks), "unrecognized state")
    done = {t["id"] for t in tasks if t["state"] == "complete"}
    worklist = (ROOT / LIST).read_text()
    rows = re.findall(r"^\| (N-\d\d) \| ([^|]+) \|", worklist, re.M)
    checked = {ident for ident, status in rows if status.strip().lstrip("*").startswith("완료")}
    require(len(rows) == 18 and checked == done, "worklist completion disagrees with evidence ledger")
    live_spec = (ROOT / SPEC).read_text()
    partial = 0
    for task in tasks:
        if task["state"] == "complete":
            verify_manifest(task)
        else:
            partial += verify_partial_checks(task, live_spec)
    sources = verify_source_binding(ledger["active_source_binding"])
    remaining = [t["id"] for t in tasks if t["state"] != "complete"]
    require(ledger["next_task"] in remaining, "next task is already marked complete")
    require(f"{len(done)}/18" in worklist and f"{len(remaining)}개" in worklist, "progress counts drifted")
    partial += verify_ontology_progress(ledger, worklist, live_spec, allowed, len(remaining))
    retired = json.loads((ROOT / RETIRED).read_text())
    cited = verify_cited_paths(args.ledger.read_text(), retired)
    print(f"refactoring progress: PASS {len(done)}/18 complete; {len(remaining)} remaining; next {ledger['next_task']}; {len(sources)} source/dependency bindings; {partial} partial checks bound; {cited} cited paths ({len(retired['documents'])} retired)")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        print(f"refactoring progress: FAIL: {error}", file=sys.stderr)
        sys.exit(1)
