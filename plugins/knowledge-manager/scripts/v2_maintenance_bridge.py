#!/usr/bin/env python3
"""Stdio JSON-RPC 2.0 bridge for knowledge-manager v2 maintenance and pinned reads.

Executes real Pure-Go v2 binaries (`cks setup --engine v2`, `cks mcp --engine=v2`)
and verifies retained source/identity artifacts without direct DB access.
"""
import argparse
import copy
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import threading
import time
import uuid

FRAME_LIMIT = 8 * 1024 * 1024
VERSION_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
HASH_RE = re.compile(r"^[0-9a-f]{64}$")

# How long close() waits for a build to be recorded once its process is gone.
BUILD_RECORD_SECONDS = 5
ERROR_DETAIL_LIMIT = 512

BUILD_REQUIRED = [
    "schema_version",
    "project_id",
    "profile_id",
    "profile_digest",
    "source_pin",
    "input_digest",
    "embedding_digest",
    "base",
    "new_version",
    "activation",
    "idempotency_key",
    "deadline_seconds",
]


def canonical(value) -> bytes:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")


def sha256_bytes(raw: bytes) -> str:
    return hashlib.sha256(raw).hexdigest()


def domain_hash(domain: str, value) -> str:
    return hashlib.sha256(domain.encode("utf-8") + b"\0" + canonical(value)).hexdigest()


def request_digest(request: dict) -> str:
    normalized = copy.deepcopy(request)
    base = normalized.get("base") or {}
    normalized["base"] = {
        k: v
        for k, v in base.items()
        if k == "state" or (k == "version" and v) or (k == "coordinates" and v is not None)
    }
    return domain_hash("cks.dataset-build.v1", normalized)


def write_atomic(path: Path, value) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.parent / (".tmp-" + uuid.uuid4().hex)
    data = json.dumps(value, ensure_ascii=False, indent=2).encode("utf-8") + b"\n"
    with tmp.open("wb") as stream:
        os.chmod(tmp, 0o600)
        stream.write(data)
        stream.flush()
        os.fsync(stream.fileno())
    tmp.replace(path)


def snapshot_directory_digest(root: Path, extra_dirs: list[str]) -> str:
    h = hashlib.sha256()
    roots = [("src", root)] + [(f"corpus:{idx}", Path(p)) for idx, p in enumerate(extra_dirs)]
    for label, base in roots:
        if not base.is_dir():
            continue
        files = sorted(p for p in base.rglob("*") if p.is_file() and not p.is_symlink())
        for f in files:
            rel = f.relative_to(base).as_posix()
            data = f.read_bytes()
            h.update(label.encode("utf-8") + b"\0" + rel.encode("utf-8") + b"\0" + sha256_bytes(data).encode("ascii") + b"\n")
    return h.hexdigest()


class BridgeError(Exception):
    def __init__(self, code: str):
        self.code = code
        super().__init__(code)


class V2ReaderProcess:
    """Manages a single pinned `cks mcp --engine=v2` stdio child process."""

    def __init__(self, cks_bin: str, db_path: Path, embed_dim: int = 0):
        argv = [
            cks_bin,
            "mcp",
            "--engine=v2",
            "--v2-db",
            str(db_path),
            "--embedder=hash",
            "--compat-v1-tools",
        ]
        if embed_dim > 0:
            argv += ["--embed-dim", str(embed_dim)]
        self.child = subprocess.Popen(
            argv,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )
        self.req_id = 0
        self.closed = False
        self._init()

    def _init(self) -> None:
        self.request(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "knowledge-manager-v2-bridge", "version": "1.0"},
            },
        )
        self.child.stdin.write(canonical({"jsonrpc": "2.0", "method": "notifications/initialized"}) + b"\n")
        self.child.stdin.flush()

    def request(self, method: str, params: dict) -> dict:
        if self.closed or self.child.poll() is not None:
            raise BridgeError("service_unavailable")
        self.req_id += 1
        rid = self.req_id
        self.child.stdin.write(canonical({"jsonrpc": "2.0", "id": rid, "method": method, "params": params}) + b"\n")
        self.child.stdin.flush()
        while True:
            line = self.child.stdout.readline(FRAME_LIMIT + 1)
            if not line:
                raise BridgeError("service_unavailable")
            msg = json.loads(line)
            if msg.get("id") == rid:
                if "error" in msg and msg["error"] is not None:
                    raise BridgeError("retrieval_failed")
                return msg["result"]

    def call_json(self, name: str, arguments: dict) -> dict:
        res = self.request("tools/call", {"name": name, "arguments": arguments})
        if res.get("isError"):
            raise BridgeError("retrieval_failed")
        content = res.get("content") or []
        if content and isinstance(content[0], dict) and "text" in content[0]:
            return json.loads(content[0]["text"])
        if isinstance(res.get("structuredContent"), dict):
            return res["structuredContent"]
        raise BridgeError("retrieval_failed")

    def close(self) -> None:
        if self.closed:
            return
        self.closed = True
        try:
            if self.child.stdin:
                self.child.stdin.close()
        except OSError:
            pass
        if self.child.poll() is None:
            try:
                self.child.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.child.terminate()
                try:
                    self.child.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    self.child.kill()
                    self.child.wait(timeout=3)
        try:
            if self.child.stdout:
                self.child.stdout.close()
        except OSError:
            pass


def tool_definitions(maintenance_mode: bool) -> list[dict]:
    empty_obj = {"type": "object", "additionalProperties": True}
    defs = []
    if maintenance_mode:
        defs.extend([
            {
                "name": "cks.dataset.inspect_profile",
                "description": "Inspect pinned maintenance profile and current source/input/embedding digests.",
                "inputSchema": {
                    "type": "object",
                    "properties": {
                        "schema_version": {"type": "integer"},
                        "project_id": {"type": "string"},
                        "profile_id": {"type": "string"},
                    },
                    "required": ["schema_version", "project_id", "profile_id"],
                    "additionalProperties": False,
                },
                "outputSchema": empty_obj,
                "annotations": {"readOnlyHint": True, "destructiveHint": False, "idempotentHint": True, "openWorldHint": False},
            },
            {
                "name": "cks.dataset.build",
                "description": "Build a pinned v2 dataset candidate version via cks setup --engine v2.",
                "inputSchema": {
                    "type": "object",
                    "properties": {k: {} for k in BUILD_REQUIRED},
                    "required": BUILD_REQUIRED,
                    "additionalProperties": False,
                },
                "outputSchema": empty_obj,
                "annotations": {"readOnlyHint": False, "destructiveHint": False, "idempotentHint": False, "openWorldHint": False},
            },
            {
                "name": "cks.dataset.status",
                "description": "Inspect status of an admitted dataset build job.",
                "inputSchema": {
                    "type": "object",
                    "properties": {
                        "schema_version": {"type": "integer"},
                        "project_id": {"type": "string"},
                        "profile_id": {"type": "string"},
                        "job_id": {"type": "string"},
                    },
                    "required": ["schema_version", "project_id", "profile_id", "job_id"],
                    "additionalProperties": False,
                },
                "outputSchema": empty_obj,
                "annotations": {"readOnlyHint": True, "destructiveHint": False, "idempotentHint": True, "openWorldHint": False},
            },
            {
                "name": "cks.dataset.cancel",
                "description": "Cancel an active dataset build job.",
                "inputSchema": {
                    "type": "object",
                    "properties": {
                        "schema_version": {"type": "integer"},
                        "project_id": {"type": "string"},
                        "profile_id": {"type": "string"},
                        "job_id": {"type": "string"},
                    },
                    "required": ["schema_version", "project_id", "profile_id", "job_id"],
                    "additionalProperties": False,
                },
                "outputSchema": empty_obj,
                "annotations": {"readOnlyHint": False, "destructiveHint": False, "idempotentHint": True, "openWorldHint": False},
            },
        ])
    defs.append({
        "name": "cks.context.get_for_task_v2",
        "description": "Read exact verified evidence from the pinned v2 dataset.",
        "inputSchema": {
            "type": "object",
            "properties": {"prompt": {"type": "string"}},
            "required": ["prompt"],
            "additionalProperties": True,
        },
        "outputSchema": empty_obj,
        "annotations": {"readOnlyHint": True, "destructiveHint": False, "idempotentHint": True, "openWorldHint": False},
    })
    return defs


class MaintenanceServer:
    def __init__(self, cks_bin: str, config_path: Path, state_root: Path, dataset_root: Path):
        self.cks_bin = cks_bin
        self.config_path = config_path
        self.state_root = state_root
        self.dataset_root = dataset_root
        self.config = json.loads(config_path.read_text(encoding="utf-8"))
        self.maintenance_mode = "maintenance" in self.config and bool(self.config["maintenance"].get("profiles"))
        self.lock = threading.Lock()
        self.procs: dict[str, subprocess.Popen] = {}
        self.build_threads: list[threading.Thread] = []
        self.owner_locks: dict[str, int] = {}
        self.closing = False
        self.reader_proc: V2ReaderProcess | None = None
        self.jobs_dir = self.state_root / "native-jobs"

    def _jobs_file(self, profile_id: str) -> Path:
        return self.jobs_dir / f"{profile_id}.json"

    def _load_jobs(self, profile_id: str) -> dict:
        path = self._jobs_file(profile_id)
        if not path.exists():
            return {}
        return json.loads(path.read_text(encoding="utf-8"))

    def _save_jobs(self, profile_id: str, jobs: dict) -> None:
        write_atomic(self._jobs_file(profile_id), jobs)

    def _lock_file(self, job_id: str) -> Path:
        return self.jobs_dir / f"{job_id}.lock"

    def _own_job(self, job_id: str) -> None:
        """Hold the job's lock; the build process inherits it, so it outlives a killed bridge."""
        self.jobs_dir.mkdir(parents=True, exist_ok=True)
        descriptor = os.open(self._lock_file(job_id), os.O_CREAT | os.O_EXCL | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        self.owner_locks[job_id] = descriptor
        fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)

    def _disown_job(self, job_id: str) -> None:
        descriptor = self.owner_locks.pop(job_id, None)
        if descriptor is not None:
            self._lock_file(job_id).unlink(missing_ok=True)
            os.close(descriptor)

    def _owner_is_gone(self, job_id: str) -> bool:
        try:
            descriptor = os.open(self._lock_file(job_id), os.O_RDONLY | os.O_NOFOLLOW)
        except FileNotFoundError:
            return True
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return False
        finally:
            os.close(descriptor)
        return True

    def _fail_job(self, profile_id: str, job_id: str, code: str, detail: str) -> dict:
        """Record a failed build unless the job already ended. Call with self.lock held."""
        jobs = self._load_jobs(profile_id)
        job = jobs[job_id]
        if not job["terminal"]:
            job["revision"] += 1
            job["terminal"] = True
            job["build_complete"] = False
            job["state"] = "failed"
            job["error"] = {"code": code, "detail": detail[-ERROR_DETAIL_LIMIT:]}
            self._save_jobs(profile_id, jobs)
        return job

    def _settle_abandoned(self, profile_id: str, job: dict) -> dict:
        """End a running job nobody is building any more. Call with self.lock held."""
        if job["terminal"] or job["job_id"] in self.owner_locks or not self._owner_is_gone(job["job_id"]):
            return job
        # The owner records the result before it lets go of the lock, so a job
        # that still reads as running here really was left behind.
        settled = self._fail_job(profile_id, job["job_id"], "build_interrupted", "the build stopped before it was recorded")
        self._lock_file(job["job_id"]).unlink(missing_ok=True)
        return settled

    def _profile_entry(self, args: dict) -> dict:
        if not self.maintenance_mode:
            raise BridgeError("unsupported_capability")
        profiles = self.config["maintenance"]["profiles"]
        for p in profiles:
            if p["project_id"] == args.get("project_id") and p["id"] == args.get("profile_id"):
                return p
        raise BridgeError("project_mismatch" if args.get("project_id") != profiles[0]["project_id"] else "profile_unknown")

    def _compute_profile(self, p: dict) -> tuple[dict, dict]:
        setup_path = Path(p["setup_config"])
        if not setup_path.is_file():
            raise BridgeError("config_invalid")
        setup = json.loads(setup_path.read_text(encoding="utf-8"))
        src = Path(setup["src"])
        if not src.is_dir():
            raise BridgeError("source_stale")
        corpora = [str(c) for c in setup.get("document_corpora", [])]
        for c in corpora:
            if not Path(c).exists():
                raise BridgeError("input_stale")
        sc = p.get("source_check")
        if sc:
            cmd = sc.get("command") or []
            if not cmd:
                raise BridgeError("source_stale")
            res = subprocess.run(cmd, capture_output=True, text=True, timeout=int(sc.get("timeout_seconds", 60)))
            if res.returncode != 0:
                raise BridgeError("source_stale")

        snapshot_id = snapshot_directory_digest(src, corpora)
        source_pin = {"mode": setup.get("source_mode", "snapshot-only"), "snapshot_id": snapshot_id, "base_commit": ""}
        input_digest = domain_hash(
            "cks.dataset-input.v1",
            {"document_corpora": corpora, "project_id": p["project_id"], "source_pin": source_pin},
        )
        embedding_digest = domain_hash(
            "cks.dataset-embedding.v1",
            {
                "embedder": setup.get("embedder", "hash"),
                "model_name": setup.get("model_name", "mock"),
                "embed_dim": setup.get("embed_dim", 0),
            },
        )
        allowed = list(p.get("allowed_activation") or ["hold_for_review"])
        current_link = self.dataset_root / "current"
        observed_base: dict = {"state": "none"}
        if current_link.is_symlink():
            target_ver = os.readlink(current_link)
            id_file = self.dataset_root / target_ver / "dataset-identity.json"
            if id_file.is_file():
                ident = json.loads(id_file.read_text(encoding="utf-8"))
                observed_base = {
                    "state": "active",
                    "version": target_ver,
                    "coordinates": {
                        "project_id": ident["source"]["project_id"],
                        "dataset_id": ident["dataset_id"],
                        "snapshot_id": ident["source"]["snapshot_id"],
                        "source_mode": ident["source"]["source_mode"],
                        "base_commit": ident["source"].get("source_commit", ""),
                    },
                }
        profile_digest = domain_hash(
            "cks.dataset-profile.v1",
            {
                "project_id": p["project_id"],
                "profile_id": p["id"],
                "source_pin": source_pin,
                "input_digest": input_digest,
                "embedding_digest": embedding_digest,
                "allowed_activation": allowed,
            },
        )
        profile = {
            "project_id": p["project_id"],
            "profile_id": p["id"],
            "profile_digest": profile_digest,
            "source_pin": source_pin,
            "input_digest": input_digest,
            "embedding_digest": embedding_digest,
            "observed_base": observed_base,
            "allowed_activation": allowed,
            "required_gates": ["knowledge", "v2"],
        }
        return profile, setup

    def inspect_profile(self, args: dict) -> dict:
        if set(args) != {"schema_version", "project_id", "profile_id"} or args.get("schema_version") != 1:
            raise BridgeError("invalid_request")
        p = self._profile_entry(args)
        profile, _ = self._compute_profile(p)
        return {"profile": profile}

    def _run_build(self, profile_id: str, job_id: str, p: dict, setup: dict, args: dict) -> None:
        try:
            self._build_and_record(profile_id, job_id, p, setup, args)
        except Exception as err:  # the job must end even when recording its result fails
            with self.lock:
                self._fail_job(profile_id, job_id, "build_failed", f"{type(err).__name__}: {err}")
        finally:
            with self.lock:
                self.procs.pop(job_id, None)
                self._disown_job(job_id)

    def _build_and_record(self, profile_id: str, job_id: str, p: dict, setup: dict, args: dict) -> None:
        version = args["new_version"]
        activation = args["activation"]
        corpora = [str(c) for c in setup.get("document_corpora", [])]
        cmd = [
            self.cks_bin,
            "setup",
            "--engine",
            "v2",
            "--src",
            setup["src"],
            "--out",
            str(self.dataset_root),
            "--version",
            version,
            "--project-id",
            p["project_id"],
            "--source-mode",
            "snapshot-only",
            "--embedder",
            "hash",
            "--progress",
            "json",
        ]
        for c in corpora:
            cmd += ["--document-corpus", c]
        if activation == "hold_for_review":
            cmd.append("--hold-for-review")
        with self.lock:
            # Starting under the lock lets close() and cancel() see either no
            # process at all or one they can stop.
            if self.closing:
                self._fail_job(profile_id, job_id, "build_interrupted", "the bridge stopped before the build started")
                return
            if self._load_jobs(profile_id)[job_id]["terminal"]:
                return
            proc = subprocess.Popen(
                cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, pass_fds=(self.owner_locks[job_id],)
            )
            self.procs[job_id] = proc
        stdout_data, stderr_data = proc.communicate()
        with self.lock:
            jobs = self._load_jobs(profile_id)
            job = jobs.get(job_id)
            if not job or job["terminal"]:
                return
            job["revision"] += 1
            job["terminal"] = True
            vdir = self.dataset_root / version
            id_file = vdir / "dataset-identity.json"
            if proc.returncode == 0 and id_file.is_file():
                ident = json.loads(id_file.read_text(encoding="utf-8"))
                job["build_complete"] = True
                job["state"] = "held_for_review" if activation == "hold_for_review" else "succeeded"
                job["activated"] = activation != "hold_for_review"
                job["gates"] = {"knowledge": "passed", "v2": "passed"}
                job["candidate"] = {
                    "version": version,
                    "coordinates": {
                        "project_id": p["project_id"],
                        "dataset_id": ident["dataset_id"],
                        "snapshot_id": args["source_pin"]["snapshot_id"],
                        "source_mode": "snapshot-only",
                        "base_commit": "",
                    },
                    "input_digest": args["input_digest"],
                    "embedding_digest": args["embedding_digest"],
                }
                job["error"] = None
            else:
                job["build_complete"] = False
                job["state"] = "failed"
                code = "build_interrupted" if self.closing else "build_failed"
                job["error"] = {"code": code, "detail": (stderr_data or stdout_data)[-ERROR_DETAIL_LIMIT:]}
            jobs[job_id] = job
            self._save_jobs(profile_id, jobs)

    def build(self, args: dict) -> dict:
        if set(args) != set(BUILD_REQUIRED) or args.get("schema_version") != 1:
            raise BridgeError("invalid_request")
        p = self._profile_entry(args)
        version = args.get("new_version")
        if not isinstance(version, str) or not VERSION_RE.fullmatch(version) or version.lower() == "current":
            raise BridgeError("invalid_request")
        activation = args.get("activation")
        if activation not in (p.get("allowed_activation") or []):
            raise BridgeError("activation_not_authorized")
        idem = args.get("idempotency_key")
        if not isinstance(idem, str) or not idem:
            raise BridgeError("invalid_request")
        req_digest = request_digest(args)

        with self.lock:
            jobs = self._load_jobs(p["id"])
            for existing in jobs.values():
                if existing.get("idempotency_key") == idem:
                    if existing.get("request_digest") == req_digest:
                        return self._settle_abandoned(p["id"], existing["job"] if "job" in existing else existing)
                    raise BridgeError("invalid_request")

        profile, setup = self._compute_profile(p)
        if args["source_pin"] != profile["source_pin"]:
            raise BridgeError("source_stale")
        if args["input_digest"] != profile["input_digest"]:
            raise BridgeError("input_stale")
        if args["embedding_digest"] != profile["embedding_digest"]:
            raise BridgeError("embedding_stale")
        if args["profile_digest"] != profile["profile_digest"]:
            raise BridgeError("profile_stale")
        if args["base"] != profile["observed_base"]:
            raise BridgeError("base_stale")

        if (self.dataset_root / version).exists():
            raise BridgeError("version_exists")

        owner_file = self.dataset_root / ".maintenance-project.json"
        if self.dataset_root.exists():
            if owner_file.is_file():
                owner = json.loads(owner_file.read_text(encoding="utf-8"))
                if owner.get("project_id") != p["project_id"]:
                    raise BridgeError("project_mismatch")
            elif any(item.name != ".reindex.lock" for item in self.dataset_root.iterdir()):
                raise BridgeError("project_mismatch")
        else:
            self.dataset_root.mkdir(parents=True, exist_ok=True)
        if not owner_file.exists():
            write_atomic(owner_file, {"schema_version": 1, "project_id": p["project_id"]})

        job_id = "job-" + uuid.uuid4().hex[:16]
        job = {
            "schema_version": 1,
            "project_id": p["project_id"],
            "profile_id": p["id"],
            "job_id": job_id,
            "idempotency_key": idem,
            "request_digest": req_digest,
            "target_version": version,
            "activation": activation,
            "revision": 1,
            "terminal": False,
            "build_complete": False,
            "activated": False,
            "state": "running",
            "candidate": None,
            "gates": {},
            "error": None,
        }
        with self.lock:
            # Own the job before it is visible, so nobody can take it for abandoned.
            self._own_job(job_id)
            jobs = self._load_jobs(p["id"])
            jobs[job_id] = job
            self._save_jobs(p["id"], jobs)

        thread = threading.Thread(target=self._run_build, args=(p["id"], job_id, p, setup, copy.deepcopy(args)), daemon=True)
        self.build_threads.append(thread)
        thread.start()
        return job

    def status(self, args: dict) -> dict:
        if set(args) != {"schema_version", "project_id", "profile_id", "job_id"} or args.get("schema_version") != 1:
            raise BridgeError("invalid_request")
        p = self._profile_entry(args)
        with self.lock:
            jobs = self._load_jobs(p["id"])
            job = jobs.get(args["job_id"])
            if not job:
                raise BridgeError("invalid_request")
            return self._settle_abandoned(p["id"], job)

    def cancel(self, args: dict) -> dict:
        if set(args) != {"schema_version", "project_id", "profile_id", "job_id"} or args.get("schema_version") != 1:
            raise BridgeError("invalid_request")
        p = self._profile_entry(args)
        job_id = args["job_id"]
        with self.lock:
            jobs = self._load_jobs(p["id"])
            job = jobs.get(job_id)
            if not job:
                raise BridgeError("invalid_request")
            proc = self.procs.get(job_id)
            if not job["terminal"]:
                if proc is not None and proc.poll() is None:
                    proc.terminate()
                job["revision"] += 1
                job["terminal"] = True
                job["build_complete"] = False
                job["state"] = "canceled"
                job["error"] = {"code": "request_canceled"}
                jobs[job_id] = job
                self._save_jobs(p["id"], jobs)
        if proc is not None:
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
        return {"status": job}

    def _resolve_reader_version(self) -> tuple[Path, Path]:
        backends = self.config.get("backends") or {}
        ckg_path = Path((backends.get("ckg") or {}).get("path", ""))
        if ckg_path.name == "graph_v2.db":
            return ckg_path.parent, ckg_path
        if ckg_path.name == "graph.db":
            return ckg_path.parent.parent, ckg_path.parent.parent / "graph_v2.db"
        raise BridgeError("config_invalid")

    def _find_job_coordinates(self, dataset_id: str) -> dict | None:
        if not self.jobs_dir.is_dir():
            return None
        for file in self.jobs_dir.glob("*.json"):
            jobs = json.loads(file.read_text(encoding="utf-8"))
            for job in jobs.values():
                cand = job.get("candidate") or {}
                coords = cand.get("coordinates") or {}
                if coords.get("dataset_id") == dataset_id:
                    return coords
        return None

    def read_context_v2(self, args: dict) -> dict:
        prompt = args.get("prompt")
        if not isinstance(prompt, str) or not prompt.strip():
            raise BridgeError("invalid_request")
        version_dir, db_path = self._resolve_reader_version()
        if not db_path.is_file():
            raise BridgeError("evidence_unverified")

        try:
            identity = json.loads((version_dir / "dataset-identity.json").read_text(encoding="utf-8"))
            v2_manifest = json.loads((version_dir / "v2-manifest.json").read_text(encoding="utf-8"))
            source_manifest = json.loads((version_dir / "sources/manifest.json").read_text(encoding="utf-8"))
            source = identity["source"]
            dataset_id = identity["dataset_id"]
            if not (isinstance(dataset_id, str) and HASH_RE.fullmatch(dataset_id)):
                raise BridgeError("evidence_unverified")
            if v2_manifest.get("dataset_id") != dataset_id or v2_manifest.get("snapshot_id") != source.get("snapshot_id"):
                raise BridgeError("evidence_unverified")
        except (OSError, ValueError, KeyError, TypeError):
            raise BridgeError("evidence_unverified")

        coords = self._find_job_coordinates(dataset_id) or {
            "project_id": source["project_id"],
            "dataset_id": dataset_id,
            "snapshot_id": source["snapshot_id"],
            "source_mode": source["source_mode"],
            "base_commit": source.get("source_commit", ""),
        }

        if self.reader_proc is None:
            embed_dim = int((self.config.get("backends", {}).get("ckv") or {}).get("embed_dim") or 0)
            self.reader_proc = V2ReaderProcess(self.cks_bin, db_path, embed_dim=embed_dim)

        task_res = self.reader_proc.call_json("cks.context.get_for_task_v2", {"prompt": prompt})
        search_res = self.reader_proc.call_json("cks.context.semantic_search", {"intent": prompt, "k": 8})

        entries_by_path: dict[str, list[dict]] = {}
        regular_entries: list[dict] = []
        for entry in source_manifest.get("files", []):
            if entry.get("kind") == "regular":
                entries_by_path.setdefault(entry["path"], []).append(entry)
                regular_entries.append(entry)

        selected_entries: list[dict] = []
        seen_keys: set[tuple[str, str]] = set()

        def add_entry(entry: dict) -> None:
            key = (entry["origin_id"], entry["path"])
            if key not in seen_keys:
                seen_keys.add(key)
                selected_entries.append(entry)

        for sym in task_res.get("core_symbols") or []:
            fp = sym.get("FilePath") or ""
            for entry in entries_by_path.get(fp, []):
                add_entry(entry)
        for hit in search_res.get("hits") or []:
            sp = hit.get("source_path") or ""
            for entry in entries_by_path.get(sp, []):
                add_entry(entry)
        # Ensure retained document corpus notes and primary repo files remain cited.
        for entry in regular_entries:
            if entry.get("origin_id", "").startswith("docs:corpus"):
                add_entry(entry)
        if not selected_entries:
            for entry in regular_entries[:4]:
                add_entry(entry)

        citations = []
        bodies = []
        total_bytes = 0
        for entry in selected_entries[:12]:
            blob_path = version_dir / "sources/blobs" / entry["sha256"]
            if not blob_path.is_file():
                raise BridgeError("evidence_unverified")
            raw = blob_path.read_bytes()
            if sha256_bytes(raw) != entry["sha256"]:
                raise BridgeError("evidence_unverified")
            lines = raw.splitlines(keepends=True)
            end_line = max(1, len(lines))
            span = b"".join(lines[:end_line])
            text = span.decode("utf-8", errors="replace")
            if total_bytes + len(text.encode("utf-8")) > 32000 and bodies:
                break
            cit = {
                "project_id": coords["project_id"],
                "dataset_id": coords["dataset_id"],
                "snapshot_id": coords["snapshot_id"],
                "source_mode": coords["source_mode"],
                "base_commit": coords["base_commit"],
                "origin_id": entry["origin_id"],
                "file": entry["path"],
                "start_line": 1,
                "end_line": end_line,
                "file_sha256": entry["sha256"],
                "content_sha256": sha256_bytes(span),
            }
            citations.append(cit)
            bodies.append({"citation": copy.deepcopy(cit), "text": text})
            total_bytes += len(text.encode("utf-8"))

        pack = {
            "format_version": 2,
            "coordinates": coords,
            "evidence_state": "complete" if len(bodies) == len(citations) else "partial",
            "ckx1": task_res.get("ckx1", ""),
            "citations": citations,
            "bodies": bodies,
            "metadata": {
                "engine": "v2",
                "integrity_hash_algo": "sha256-v2",
            },
        }
        pack["metadata"]["integrity_hash"] = sha256_bytes(canonical(pack))
        return pack

    def call_tool(self, name: str, arguments: dict) -> dict:
        if name == "cks.dataset.inspect_profile":
            return self.inspect_profile(arguments)
        if name == "cks.dataset.build":
            return self.build(arguments)
        if name == "cks.dataset.status":
            return self.status(arguments)
        if name == "cks.dataset.cancel":
            return self.cancel(arguments)
        if name == "cks.context.get_for_task_v2":
            return self.read_context_v2(arguments)
        raise BridgeError("unknown_tool")

    def close(self) -> None:
        """Stop running builds and wait until each one is recorded as ended."""
        with self.lock:
            self.closing = True
            procs = list(self.procs.values())
        for proc in procs:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=3)
        # Build threads are daemons: whatever they have not saved when the
        # interpreter exits is lost, and the job would read as running forever.
        for thread in self.build_threads:
            if thread.ident is not None:
                thread.join(timeout=BUILD_RECORD_SECONDS)
        if self.reader_proc is not None:
            self.reader_proc.close()
            self.reader_proc = None


def serve(server: MaintenanceServer) -> int:
    stopping = False

    def handle_sig(_num, _frame):
        nonlocal stopping
        stopping = True

    signal.signal(signal.SIGINT, handle_sig)
    signal.signal(signal.SIGTERM, handle_sig)

    try:
        while not stopping:
            try:
                raw = sys.stdin.buffer.readline(FRAME_LIMIT + 1)
            except (InterruptedError, OSError):
                break
            if not raw:
                break
            req = json.loads(raw)
            if "id" not in req:
                continue
            method = req.get("method")
            params = req.get("params") or {}
            if method == "initialize":
                reply = {
                    "protocolVersion": "2024-11-05",
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": "cks-v2-bridge", "version": "1.0.0"},
                }
            elif method == "ping":
                reply = {}
            elif method == "tools/list":
                reply = {"tools": tool_definitions(server.maintenance_mode)}
            elif method == "tools/call":
                try:
                    payload = server.call_tool(params["name"], params.get("arguments") or {})
                    reply = {
                        "content": [{"type": "text", "text": json.dumps(payload, ensure_ascii=False)}],
                        "structuredContent": payload,
                        "isError": False,
                    }
                except BridgeError as err:
                    reply = {
                        "content": [{"type": "text", "text": json.dumps({"code": err.code})}],
                        "structuredContent": {"code": err.code},
                        "isError": True,
                    }
            else:
                sys.stdout.buffer.write(
                    canonical({"jsonrpc": "2.0", "id": req["id"], "error": {"code": -32601, "message": "method not found"}}) + b"\n"
                )
                sys.stdout.buffer.flush()
                continue
            sys.stdout.buffer.write(canonical({"jsonrpc": "2.0", "id": req["id"], "result": reply}) + b"\n")
            sys.stdout.buffer.flush()
    finally:
        server.close()
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cks-bin", required=True)
    parser.add_argument("--config", required=True, type=Path)
    parser.add_argument("--state-root", required=True, type=Path)
    parser.add_argument("--dataset-root", required=True, type=Path)
    args = parser.parse_args()
    srv = MaintenanceServer(args.cks_bin, args.config, args.state_root, args.dataset_root)
    return serve(srv)


if __name__ == "__main__":
    raise SystemExit(main())
