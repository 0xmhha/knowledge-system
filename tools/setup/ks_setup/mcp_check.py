"""Talk to a freshly started `cks mcp` over stdio, the way a coding agent does."""
from __future__ import annotations

import json
import queue
import re
import subprocess
import threading
import time
from pathlib import Path
from typing import Any, Dict, List, Optional


def stdio_variant(http_config: str) -> str:
    """Rewrite a gen-config YAML so the server speaks MCP over stdio.

    gen-config only writes HTTP listeners; the listen block is flat and
    machine-written, so two anchored line substitutions are enough.
    """
    text, n1 = re.subn(r"(?m)^(\s+)mcp_stdio: false$", r"\1mcp_stdio: true", http_config)
    text, n2 = re.subn(r"(?m)^(\s+)transport: http$", r"\1transport: stdio", text)
    if n1 != 1 or n2 != 1:
        raise ValueError("unexpected cks config layout: listen block not found")
    return text


class StdioClient:
    def __init__(self, cks: Path, config: Optional[Path] = None, timeout: float = 120.0,
                 argv: Optional[List[str]] = None) -> None:
        self.timeout = timeout
        cmd = list(argv) if argv is not None else [str(cks), "mcp", "--config", str(config)]
        self.proc = subprocess.Popen(cmd, stdin=subprocess.PIPE,
                                     stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.lines: "queue.Queue[Optional[str]]" = queue.Queue()
        self.stderr: list = []
        threading.Thread(target=self._pump, daemon=True).start()
        threading.Thread(target=self._drain, daemon=True).start()
        self.next_id = 1

    def _pump(self) -> None:
        assert self.proc.stdout is not None
        for line in self.proc.stdout:
            self.lines.put(line)
        self.lines.put(None)

    def _drain(self) -> None:
        assert self.proc.stderr is not None
        for line in self.proc.stderr:
            self.stderr.append(line)

    def _send(self, msg: Dict[str, Any]) -> None:
        assert self.proc.stdin is not None
        self.proc.stdin.write(json.dumps(msg) + "\n")
        self.proc.stdin.flush()

    def request(self, method: str, params: Dict[str, Any]) -> Dict[str, Any]:
        ident = self.next_id
        self.next_id += 1
        self._send({"jsonrpc": "2.0", "id": ident, "method": method, "params": params})
        while True:
            try:
                line = self.lines.get(timeout=self.timeout)
            except queue.Empty:
                raise TimeoutError(f"no answer to {method} within {self.timeout:.0f}s") from None
            if line is None:
                tail = "".join(self.stderr[-5:]).strip()
                raise RuntimeError(f"server exited: {tail or 'no output'}")
            try:
                obj = json.loads(line)
            except ValueError:
                continue
            if obj.get("id") == ident:
                if "error" in obj:
                    raise RuntimeError(f"{method}: {obj['error'].get('message', obj['error'])}")
                return obj.get("result", {})

    def initialize(self) -> Dict[str, Any]:
        result = self.request("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                             "clientInfo": {"name": "ks-setup", "version": "1"}})
        self._send({"jsonrpc": "2.0", "method": "notifications/initialized"})
        return result

    def call_raw(self, tool: str, arguments: Dict[str, Any]) -> Dict[str, Any]:
        return self.request("tools/call", {"name": tool, "arguments": arguments})

    def call(self, tool: str, arguments: Dict[str, Any]) -> Dict[str, Any]:
        result = self.request("tools/call", {"name": tool, "arguments": arguments})
        return result.get("structuredContent") or {}

    def list_tools(self) -> list:
        return [t.get("name") for t in self.request("tools/list", {}).get("tools", [])]

    def close(self) -> None:
        try:
            if self.proc.stdin:
                self.proc.stdin.close()
            self.proc.wait(timeout=30)
        except subprocess.TimeoutExpired:
            self.proc.kill()
            self.proc.wait()


def busiest_function(graph_db: Path) -> Optional[str]:
    """The production function with the most production callers: a seed that
    exercises the review index the way an agent's first question would."""
    import sqlite3
    try:
        conn = sqlite3.connect(f"file:{graph_db}?mode=ro&immutable=1", uri=True)
        try:
            row = conn.execute(
                "SELECT n.qualified_name FROM code_edges e JOIN nodes n ON n.id = e.dst "
                "WHERE e.type IN ('calls','invokes') AND n.type IN ('Function','Method') "
                "GROUP BY e.dst ORDER BY count(*) DESC LIMIT 1").fetchone()
        finally:
            conn.close()
    except sqlite3.Error:
        return None
    return row[0] if row else None


def smoke_queries(cks: Path, config: Path, symbol: Optional[str], with_vector: bool) -> Dict[str, Any]:
    """Ask the questions a coding agent asks first and record whether they answer."""
    out: Dict[str, Any] = {}
    client = StdioClient(cks, config)
    try:
        client.initialize()
        if symbol:
            started = time.monotonic()
            r = client.call_raw("cks.context.review_function", {"symbol": symbol})
            sc = r.get("structuredContent") or {}
            code = sc.get("code") or {}
            out["review_function"] = {
                "symbol": symbol, "ok": not r.get("isError"), "ms": round((time.monotonic() - started) * 1000),
                "callers": len(code.get("callers") or []), "call_sites": code.get("call_sites_total"),
                "commits": (sc.get("history") or {}).get("commits_total"),
                "test_callers": (sc.get("tests") or {}).get("callers_total")}
        if with_vector:
            prompt = f"Where is {symbol.rsplit('.', 1)[-1]} implemented and who calls it?" if symbol else "Where is the entry point?"
            started = time.monotonic()
            r = client.call_raw("cks.context.get_for_task_v2", {"prompt": prompt})
            sc = r.get("structuredContent") or {}
            out["get_for_task_v2"] = {"prompt": prompt, "ok": not r.get("isError"),
                                      "ms": round((time.monotonic() - started) * 1000),
                                      "citations": len(sc.get("citations") or [])}
    finally:
        client.close()
    return out


def health(cks: Path, config: Path) -> Dict[str, Any]:
    """Return a compact view of cks.ops.health plus the tool count."""
    client = StdioClient(cks, config)
    try:
        client.initialize()
        tools = client.list_tools()
        h = client.call("cks.ops.health", {})
    finally:
        client.close()
    backends = h.get("backends") or {}
    graph, vector = backends.get("graph") or {}, backends.get("vector") or {}
    return {
        "status": h.get("status"),
        "serviceable": h.get("serviceable"),
        "tools": len(tools),
        "graph_reachable": graph.get("reachable"),
        "graph_schema": graph.get("schema_version"),
        "indexed_head": graph.get("indexed_head"),
        "vector_reachable": vector.get("reachable"),
        "vector_reason": vector.get("reason"),
    }


def semantic_status(cks: Path, config: Path) -> Dict[str, Any]:
    """Query the pinned semantic readiness tool without model queries or writes."""
    client = StdioClient(cks, config)
    try:
        client.initialize()
        if "cks.semantic.status" not in client.list_tools():
            return {"availability": "unsupported", "reason": "semantic_status_tool_missing"}
        return client.call("cks.semantic.status", {})
    finally:
        client.close()


def _parse_text_json(result: Dict[str, Any]) -> Dict[str, Any]:
    """Parse JSON returned inside MCP TextContent (v2 facade format='json')."""
    for item in result.get("content") or []:
        text = item.get("text") if isinstance(item, dict) else None
        if text:
            try:
                parsed = json.loads(text)
                if isinstance(parsed, dict):
                    return parsed
            except ValueError:
                continue
    return {}


def v2_busiest_symbol(v2_db: Path) -> Optional[str]:
    """Pick the production callable with the highest in_degree in graph_v2.db."""
    import sqlite3
    try:
        conn = sqlite3.connect(f"file:{v2_db}?mode=ro&immutable=1", uri=True)
        try:
            row = conn.execute(
                "SELECT simple_name FROM symbols "
                "WHERE view_gen = (SELECT view_gen FROM view_generations WHERE state = 'active' ORDER BY view_gen DESC LIMIT 1) "
                "AND layer = 'production' AND kind = 'callable' "
                "ORDER BY in_degree DESC, sym_pk ASC LIMIT 1"
            ).fetchone()
            if not row:
                row = conn.execute(
                    "SELECT simple_name FROM symbols "
                    "WHERE view_gen = (SELECT view_gen FROM view_generations WHERE state = 'active' ORDER BY view_gen DESC LIMIT 1) "
                    "ORDER BY in_degree DESC, sym_pk ASC LIMIT 1"
                ).fetchone()
        finally:
            conn.close()
    except sqlite3.Error:
        return None
    return row[0] if row else None


def v2_health(cks: Path, argv: List[str]) -> Dict[str, Any]:
    """Start `cks mcp --engine=v2` over stdio and query tools/list + code_workspace."""
    client = StdioClient(cks, argv=argv)
    try:
        client.initialize()
        tools = client.list_tools()
        raw = client.call_raw("code_workspace", {"format": "json"})
        if raw.get("isError"):
            raise RuntimeError("code_workspace returned error")
        ws = _parse_text_json(raw)
    finally:
        client.close()
    stats = ws.get("stats") or {}
    gen = ws.get("generation") or {}
    view_gen = ws.get("view_gen") or 0
    return {
        "engine": "v2",
        "status": "ok" if view_gen > 0 else "degraded",
        "serviceable": bool(view_gen > 0),
        "tools": len(tools),
        "tool_names": tools,
        "view_gen": view_gen,
        "indexed_head": gen.get("CommitSHA") or gen.get("commit_sha") or "",
        "files": stats.get("FileBlobs") or 0,
        "symbols": stats.get("Symbols") or 0,
        "edges": stats.get("Edges") or 0,
        "vector_chunks": stats.get("VectorChunks") or 0,
        "chunk_symbol_links": stats.get("ChunkSymbolLinks") or 0,
    }


def v2_smoke_queries(cks: Path, argv: List[str], symbol: Optional[str]) -> Dict[str, Any]:
    """Run compact v2 smoke queries (code_locate + code_context) over stdio."""
    out: Dict[str, Any] = {}
    client = StdioClient(cks, argv=argv)
    try:
        client.initialize()
        if symbol:
            started = time.monotonic()
            r = client.call_raw("code_locate", {"query": symbol, "format": "json"})
            payload = _parse_text_json(r)
            out["code_locate"] = {
                "symbol": symbol,
                "ok": not r.get("isError") and not payload.get("abstained"),
                "ms": round((time.monotonic() - started) * 1000),
                "matches": len(payload.get("matches") or []),
            }
            started = time.monotonic()
            r = client.call_raw("code_context", {"query": symbol, "format": "json"})
            payload = _parse_text_json(r)
            out["code_context"] = {
                "symbol": symbol,
                "ok": not r.get("isError") and not payload.get("abstained"),
                "ms": round((time.monotonic() - started) * 1000),
                "core_symbols": len(payload.get("core_symbols") or []),
                "used_tokens": payload.get("used_tokens") or 0,
            }
    finally:
        client.close()
    return out
