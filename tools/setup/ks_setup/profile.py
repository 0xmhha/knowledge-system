"""Measure a built dataset so two builds can be compared side by side.

Reads the engine manifests and runs a few read-only SQLite counts. Every
database is opened with mode=ro&immutable=1, so profiling never writes
sidecar files into a served version.
"""
from __future__ import annotations

import json
import sqlite3
from pathlib import Path
from typing import Any, Dict, Optional


def _ro(db: Path) -> sqlite3.Connection:
    return sqlite3.connect(f"file:{db}?mode=ro&immutable=1", uri=True)


def _one(conn: sqlite3.Connection, sql: str) -> Optional[int]:
    try:
        row = conn.execute(sql).fetchone()
    except sqlite3.Error:
        return None  # table absent in an older schema
    return row[0] if row else None


def _grouped(conn: sqlite3.Connection, sql: str) -> Dict[str, int]:
    try:
        return {str(k or ""): v for k, v in conn.execute(sql).fetchall()}
    except sqlite3.Error:
        return {}


def graph_profile(graph_dir: Path) -> Dict[str, Any]:
    out: Dict[str, Any] = {}
    manifest = graph_dir / "manifest.json"
    if manifest.is_file():
        m = json.loads(manifest.read_text())
        out.update(schema_version=m.get("schema_version"), src_commit=m.get("src_commit"),
                   languages=m.get("languages"), files=len(m.get("files") or []),
                   nodes=(m.get("stats") or {}).get("nodes"), edges=(m.get("stats") or {}).get("edges"))
    db = graph_dir / "graph.db"
    if db.is_file():
        conn = _ro(db)
        try:
            types = _grouped(conn, "SELECT type, count(*) FROM nodes GROUP BY type")
            out.update(
                functions=types.get("Function", 0) + types.get("Method", 0),
                commits=types.get("Commit", 0),
                policy_nodes=types.get("Policy", 0),
                security_pattern_nodes=types.get("SecurityPattern", 0),
                governed_by_edges=_one(conn, "SELECT count(*) FROM edges WHERE +type = 'governed_by'"),
                node_pr_links=_one(conn, "SELECT count(*) FROM node_prs"),
                test_nodes=_one(conn, "SELECT count(*) FROM nodes WHERE is_test = 1"),
                review_code_edges=_one(conn, "SELECT count(*) FROM code_edges"),
            )
        finally:
            conn.close()
        out["db_bytes"] = db.stat().st_size
    return out


def vector_profile(vector_dir: Path) -> Dict[str, Any]:
    out: Dict[str, Any] = {}
    manifest = vector_dir / "manifest.json"
    if manifest.is_file():
        m = json.loads(manifest.read_text())
        out.update(chunks=m.get("chunk_count"), languages=m.get("languages"),
                   model=m.get("embedding_model"), dim=m.get("embedding_dim"),
                   policy=((m.get("sources") or {}).get("policy") or {}).get("path"))
    db = vector_dir / "vector.db"
    if db.is_file():
        conn = _ro(db)
        try:
            out.update(
                chunk_kinds=_grouped(conn, "SELECT chunk_kind, count(*) FROM chunks GROUP BY chunk_kind"),
                categorized=_one(conn, "SELECT count(*) FROM chunks WHERE category IS NOT NULL AND category != ''"),
                with_guidance=_one(conn, "SELECT count(*) FROM chunks WHERE guidance IS NOT NULL AND guidance != ''"),
                with_canonical_id=_one(conn, "SELECT count(*) FROM chunks WHERE canonical_id IS NOT NULL AND canonical_id != ''"),
                domain_chunks=_one(conn, "SELECT count(*) FROM chunks WHERE category = 'domain'"),
                flow_chunks=_one(conn, "SELECT count(*) FROM chunks WHERE flow_meta IS NOT NULL AND flow_meta != ''"),
                test_chunks=_one(conn, "SELECT count(*) FROM chunks WHERE is_test = 1"),
            )
        finally:
            conn.close()
        out["db_bytes"] = db.stat().st_size
    return out


def v2_profile(root: Path) -> Dict[str, Any]:
    """Profile a unified CKS v2 single-DB dataset (<root>/graph_v2.db)."""
    out: Dict[str, Any] = {}
    manifest = root / "v2-manifest.json"
    if manifest.is_file():
        m = json.loads(manifest.read_text())
        out.update(
            schema_version=m.get("schema_version"),
            src_commit=m.get("src_commit"),
            view_gen=m.get("view_gen"),
            files=m.get("files"),
            symbols=m.get("symbols"),
            edges=m.get("edges"),
            vector_chunks=m.get("vector_chunks"),
            chunk_symbol_links=m.get("chunk_symbol_links"),
            change_requests=m.get("change_requests"),
            safety_findings=m.get("safety_findings"),
            model=m.get("embed_model"),
            dim=m.get("embed_dim"),
            embedder=m.get("embedder"),
        )
    db = root / "graph_v2.db"
    if db.is_file():
        conn = _ro(db)
        try:
            vg = out.get("view_gen")
            if not vg:
                row = conn.execute(
                    "SELECT view_gen, COALESCE(commit_sha, '') FROM view_generations "
                    "WHERE state = 'active' ORDER BY view_gen DESC LIMIT 1"
                ).fetchone()
                if row:
                    vg = row[0]
                    out["view_gen"] = vg
                    if not out.get("src_commit"):
                        out["src_commit"] = row[1]
            if vg:
                out["files"] = _one(conn, f"SELECT count(*) FROM file_blobs WHERE view_gen = {int(vg)}")
                out["languages"] = _grouped(conn, f"SELECT language, count(*) FROM file_blobs WHERE view_gen = {int(vg)} GROUP BY language")
                out["symbols"] = _one(conn, f"SELECT count(*) FROM symbols WHERE view_gen = {int(vg)}")
                out["callables"] = _one(conn, f"SELECT count(*) FROM symbols WHERE view_gen = {int(vg)} AND kind = 'callable'")
                out["edges"] = _one(conn, f"SELECT count(*) FROM edges WHERE view_gen = {int(vg)}")
                out["safety_findings"] = _one(conn, f"SELECT count(*) FROM safety_findings WHERE view_gen = {int(vg)}")
            out["vector_chunks"] = _one(conn, "SELECT count(*) FROM vector_chunks")
            out["chunk_kinds"] = _grouped(conn, "SELECT source_kind, count(*) FROM vector_chunks GROUP BY source_kind")
            out["chunk_symbol_links"] = _one(conn, "SELECT count(*) FROM chunk_symbol_links")
            out["change_requests"] = _one(conn, "SELECT count(*) FROM change_requests")
            if not out.get("model"):
                row = conn.execute(
                    "SELECT embed_model, dims FROM vector_chunks WHERE embed_model != '' AND dims > 0 LIMIT 1"
                ).fetchone()
                if row:
                    out["model"], out["dim"] = row[0], row[1]
        finally:
            conn.close()
        out["db_bytes"] = db.stat().st_size
    return out


def dataset_profile(serving_dir: Path) -> Dict[str, Any]:
    """Profile <serving_dir>/graph + vector (v1) or <serving_dir>/graph_v2.db (v2)."""
    root = serving_dir.resolve()
    if (root / "graph_v2.db").is_file() and not (root / "graph" / "graph.db").is_file():
        return {"path": str(root), "engine": "v2", "v2": v2_profile(root)}
    profile: Dict[str, Any] = {"path": str(root), "graph": graph_profile(root / "graph")}
    if (root / "vector").exists():
        profile["vector"] = vector_profile(root / "vector")
    return profile


def summary_lines(profile: Dict[str, Any]) -> list:
    if profile.get("engine") == "v2" and profile.get("v2"):
        v2 = profile["v2"]
        lines = [
            f"Unified v2 DB:  view_gen={v2.get('view_gen')}, {v2.get('files')} files, "
            f"{v2.get('symbols')} symbols ({v2.get('callables')} callables), {v2.get('edges')} edges, "
            f"{v2.get('change_requests')} CRs, {v2.get('safety_findings')} findings"
        ]
        if v2.get("vector_chunks"):
            lines.append(
                f"Knowledge:      {v2.get('vector_chunks')} vector chunks ({v2.get('model')}, {v2.get('dim')}d), "
                f"{v2.get('chunk_symbol_links')} symbol links"
            )
        return lines
    g, v = profile.get("graph") or {}, profile.get("vector") or {}
    lines = [f"Graph:          {g.get('files')} files, {g.get('nodes')} nodes, {g.get('edges')} edges, "
             f"{g.get('functions')} functions, {g.get('commits')} commits, "
             f"{g.get('policy_nodes')} policies / {g.get('governed_by_edges')} governed_by"]
    if v:
        lines.append(f"Vector:         {v.get('chunks')} chunks ({v.get('model')}, {v.get('dim')}d), "
                     f"{v.get('categorized')} categorized, {v.get('with_guidance')} with guidance, "
                     f"{v.get('domain_chunks')} domain, {v.get('flow_chunks')} flow")
    return lines


# Metrics worth comparing between two builds of the same project, as
# (label, section, key). Nested dicts (languages, chunk kinds) are flattened.
COMPARE_KEYS = [
    ("graph schema", "graph", "schema_version"), ("source commit", "graph", "src_commit"),
    ("graph files", "graph", "files"), ("graph nodes", "graph", "nodes"), ("graph edges", "graph", "edges"),
    ("functions + methods", "graph", "functions"), ("commits", "graph", "commits"),
    ("policy nodes", "graph", "policy_nodes"), ("governed_by edges", "graph", "governed_by_edges"),
    ("node-PR links", "graph", "node_pr_links"), ("vector chunks", "vector", "chunks"),
    ("categorized chunks", "vector", "categorized"), ("chunks with guidance", "vector", "with_guidance"),
    ("chunks with canonical_id", "vector", "with_canonical_id"), ("domain chunks", "vector", "domain_chunks"),
    ("flow chunks", "vector", "flow_chunks"), ("test chunks", "vector", "test_chunks"),
    ("v2 view_gen", "v2", "view_gen"), ("v2 source commit", "v2", "src_commit"),
    ("v2 files", "v2", "files"), ("v2 symbols", "v2", "symbols"),
    ("v2 callables", "v2", "callables"), ("v2 edges", "v2", "edges"),
    ("v2 vector chunks", "v2", "vector_chunks"), ("v2 symbol links", "v2", "chunk_symbol_links"),
    ("v2 change requests", "v2", "change_requests"), ("v2 safety findings", "v2", "safety_findings"),
]


def compare(this: Dict[str, Any], other: Dict[str, Any]) -> list:
    """Rows of (metric, this value, other value) for the shared metrics."""
    rows = []
    for label, section, key in COMPARE_KEYS:
        a, b = (this.get(section) or {}).get(key), (other.get(section) or {}).get(key)
        if a is None and b is None:
            continue
        rows.append((label, a, b))
    for section, key in (("graph", "languages"), ("vector", "languages"), ("vector", "chunk_kinds"),
                         ("v2", "languages"), ("v2", "chunk_kinds")):
        a, b = (this.get(section) or {}).get(key) or {}, (other.get(section) or {}).get(key) or {}
        for name in sorted(set(a) | set(b)):
            rows.append((f"{section} {key[:-1] if key.endswith('s') else key}: {name}", a.get(name), b.get(name)))
    return rows


def retained_versions(out: Path) -> Dict[str, Any]:
    """Version directories under a versioned dataset root and their disk use."""
    versions = sorted(p for p in out.iterdir() if p.is_dir() and not p.is_symlink() and p.name.startswith("v")) \
        if out.is_dir() else []
    total = 0
    for v in versions:
        for f in v.rglob("*"):
            try:
                if f.is_file() and not f.is_symlink():
                    total += f.stat().st_size
            except OSError:
                continue
    return {"count": len(versions), "bytes": total, "labels": [v.name for v in versions]}
