#!/usr/bin/env python3
"""Probe one v2 MCP process before and after an external dataset swap.

The control directory receives ready.json, then waits for a file named next.
It writes after.json and exits. The shell can swap current between markers.
"""

import json
import pathlib
import re
import select
import subprocess
import sys
import time


def request(proc, message, request_id, timeout=20):
    proc.stdin.write(json.dumps(message, separators=(",", ":")) + "\n")
    proc.stdin.flush()
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"MCP process exited {proc.returncode}")
        if not select.select([proc.stdout], [], [], 0.25)[0]:
            continue
        line = proc.stdout.readline()
        if not line:
            raise RuntimeError("MCP stream ended")
        response = json.loads(line)
        if response.get("id") == request_id:
            if "error" in response:
                raise RuntimeError(response["error"])
            return response["result"]
    raise TimeoutError(f"MCP request {request_id} timed out")


def tool(proc, request_id, name, arguments):
    result = request(
        proc,
        {"jsonrpc": "2.0", "id": request_id, "method": "tools/call",
         "params": {"name": name, "arguments": arguments}},
        request_id,
    )
    if result.get("isError"):
        raise RuntimeError(f"tool {name} failed: {result}")
    if "structuredContent" in result and isinstance(result["structuredContent"], dict):
        return result["structuredContent"]
    if "structured_content" in result and isinstance(result["structured_content"], dict):
        return result["structured_content"]
    content = result.get("content") or []
    if content and isinstance(content[0], dict) and "text" in content[0]:
        return json.loads(content[0]["text"])
    return result


def parse_workspace_ckx1(ckx1: str) -> dict:
    out = {}
    for line in ckx1.splitlines():
        if "\t" in line:
            k, v = line.split("\t", 1)
            out[k.strip()] = v.strip()
    m = re.search(r"\bview_gen=(\d+)", ckx1)
    if m and "view_gen" not in out:
        out["view_gen"] = m.group(1)
    return out


def snapshot(proc, ws_id, search_id, task_id, prompt="Where is the committed guide?"):
    ws = tool(proc, ws_id, "code_workspace", {"format": "json"})
    ws_fields = parse_workspace_ckx1(ws.get("ckx1", ""))
    search = tool(proc, search_id, "cks.context.semantic_search", {"intent": prompt, "k": 10})
    ctx = tool(proc, task_id, "cks.context.get_for_task_v2", {"prompt": prompt})
    hits = search.get("hits") or []
    citation_files = sorted({h["source_path"] for h in hits if h.get("source_path")})
    core_files = sorted({s["FilePath"] for s in (ctx.get("core_symbols") or []) if s.get("FilePath")})
    return {
        "serviceable": True,
        "engine": ctx.get("engine", "v2"),
        "schema_version": ctx.get("schema_version"),
        "commit": ws_fields.get("commit_sha", ""),
        "view_gen": int(ws_fields.get("view_gen", 0)),
        "citation_files": sorted(set(citation_files) | set(core_files)),
        "hit_count": len(hits),
        "abstained": bool(ctx.get("abstained", False)),
    }


def main():
    binary, target = sys.argv[1:3]
    once = len(sys.argv) == 5 and sys.argv[3] == "--once"
    if once:
        prompt = sys.argv[4]
        control = None
        log_path = pathlib.Path(target).with_suffix(".mcp.log")
    else:
        control = pathlib.Path(sys.argv[3])
        control.mkdir(parents=True, exist_ok=True)
        log_path = control / "server.log"
    target_path = pathlib.Path(target)
    if target_path.is_dir() or target_path.name == "graph_v2.db":
        cmd = [binary, "mcp", "--engine=v2", "--dataset" if target_path.is_dir() else "--v2-db", target, "--embedder=hash", "--compat-v1-tools"]
    else:
        cmd = [binary, "mcp", "--config", target, "--embedder=hash", "--compat-v1-tools"]
    with log_path.open("w") as log:
        proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log,
            text=True, bufsize=1,
        )
        try:
            request(proc, {"jsonrpc": "2.0", "id": 1, "method": "initialize",
                           "params": {"protocolVersion": "2025-03-26", "capabilities": {},
                                      "clientInfo": {"name": "wbs-probe", "version": "1"}}}, 1)
            proc.stdin.write('{"jsonrpc":"2.0","method":"notifications/initialized"}\n')
            proc.stdin.flush()
            if once:
                print(json.dumps(snapshot(proc, 2, 3, 4, prompt)))
                return
            (control / "ready.json").write_text(json.dumps(snapshot(proc, 2, 3, 4)))
            deadline = time.monotonic() + 60
            while not (control / "next").exists():
                if time.monotonic() > deadline:
                    raise TimeoutError("waiting for dataset swap")
                time.sleep(0.1)
            (control / "after.json").write_text(json.dumps(snapshot(proc, 5, 6, 7)))
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()


if __name__ == "__main__":
    main()
