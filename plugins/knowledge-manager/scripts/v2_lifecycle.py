"""CKS v2 single-DB (graph_v2.db) lifecycle helpers for knowledge-manager.

Preserves registration.json schema v1 integrity and approval-first governance:
- v2-sync runs in-place incremental `cks reindex --v2` (never auto-promotes
  pending_decisions and never mutates source files).
- v2-status inspects graph_v2.db strictly via the CKS-EXT-1 stdio JSON-RPC 2.0
  read-only bridge (`cks ext bridge --db <path>`, never opens SQLite directly
  and never creates WAL/SHM sidecar files).
- v2-serve/v2-connect launch the pinned `cks mcp --engine=v2` over stdio.
"""
import json
import os
from pathlib import Path
import queue
import subprocess
import threading

from manager import Failure, canonical, dataset_owner, require, strict_read, sync_dir, write_new

V2_REQUIRED_TOOLS = {
    'code_locate',
    'code_context',
    'code_flow',
    'code_impact',
    'code_verify_logic',
    'code_rationale',
    'code_workspace',
}


def load_v2_setup(r):
    setup = strict_read(Path(r['state_root']) / 'setup.json')
    raw_engine = setup.get('engine')
    if raw_engine is None:
        engine = 'v2'
    elif isinstance(raw_engine, str):
        engine = raw_engine.strip().lower() or 'v2'
    else:
        engine = ''
    require(engine == 'v2', 'v2_engine_required')
    return setup


def v2_db_path(r):
    return Path(r['dataset_root']) / 'graph_v2.db'


def _resolve_readable_v2_db(r):
    """Return graph_v2.db for reading/serving, supporting both direct and versioned current/ layouts."""
    direct = v2_db_path(r)
    if direct.exists():
        require(direct.is_file() and not direct.is_symlink(), 'v2_db_invalid')
        return direct
    dataset = Path(r['dataset_root']).resolve()
    current = dataset / 'current'
    if current.exists():
        resolved_dir = current.resolve()
        try:
            resolved_dir.relative_to(dataset)
        except ValueError:
            raise Failure('v2_db_invalid')
        candidate = resolved_dir / 'graph_v2.db'
        if candidate.is_file() and not candidate.is_symlink():
            return candidate
    return None


def ensure_v2_dataset_owner(r):
    dataset = Path(r['dataset_root'])
    dataset_owner(dataset, r['project_id'])
    owner_file = dataset / '.maintenance-project.json'
    if not owner_file.exists():
        dataset.mkdir(parents=True, exist_ok=True)
        write_new(owner_file, {'schema_version': 1, 'project_id': r['project_id']})
        sync_dir(dataset)
    return dataset


def v2_embedder_args(setup):
    embedder = setup.get('embedder', 'ollama')
    if embedder == 'mock':
        embedder = 'hash'
    argv = ['--embedder', embedder]
    if embedder == 'ollama':
        model = setup.get('model_name') or 'qwen3-embedding:0.6b'
        argv += ['--embed-model', model]
        if setup.get('ollama_url'):
            argv += ['--ollama-url', setup['ollama_url']]
    embed_dim = setup.get('embed_dim') or 0
    if embed_dim > 0:
        argv += ['--embed-dim', str(embed_dim)]
    return argv


def v2_mcp_argv(r, setup, compat_v1_tools=False, enable_governance_tools=False):
    db_path = _resolve_readable_v2_db(r)
    require(db_path is not None, 'v2_db_missing')
    argv = [
        r['binaries']['cks']['path'],
        'mcp',
        '--engine=v2',
        '--v2-db',
        str(db_path),
        '--name',
        r['project_id'],
    ] + v2_embedder_args(setup)
    if compat_v1_tools:
        argv.append('--compat-v1-tools')
    if enable_governance_tools:
        argv.append('--enable-governance-tools')
    return argv


def v2_sync(r, force=False, max_git_commits=200, with_knowledge=True):
    require(type(max_git_commits) is int and max_git_commits >= 0, 'invalid_request')
    setup = load_v2_setup(r)
    ensure_v2_dataset_owner(r)
    db_path = v2_db_path(r)
    argv = [
        r['binaries']['cks']['path'],
        'reindex',
        '--v2',
        '--src',
        r['source_root'],
        '--db',
        str(db_path),
        '--json',
        f'--with-knowledge={"true" if with_knowledge else "false"}',
    ]
    if with_knowledge:
        argv += v2_embedder_args(setup)
        if max_git_commits > 0:
            argv += ['--max-git-commits', str(max_git_commits)]
    if force:
        argv.append('--force')
    proc = subprocess.run(argv, capture_output=True, text=True, timeout=3600)
    require(proc.returncode == 0, 'v2_sync_failed')
    require(db_path.is_file() and not db_path.is_symlink(), 'v2_sync_failed')
    try:
        reindex = json.loads(proc.stdout)
    except ValueError:
        raise Failure('v2_sync_failed')
    return {
        'schema_version': 1,
        'stage': 'v2_synced',
        'engine': 'v2',
        'project_id': r['project_id'],
        'profile_id': r['profile_id'],
        'db_path': str(db_path),
        'incremental': not force,
        'auto_promoted_decisions': False,
        'source_modified': False,
        'reindex': reindex,
    }


def _rpc_bridge_status(cks_bin, db_path):
    """Query workspace status over stdio JSON-RPC 2.0 via `cks ext bridge`."""
    argv = [cks_bin, 'ext', 'bridge', '--db', str(db_path)]
    requests = [
        {
            'jsonrpc': '2.0',
            'id': 1,
            'method': 'cks.ext.handshake',
            'params': {
                'name': 'knowledge-manager',
                'version': '1.0.0',
                'protocol': 'CKS-EXT-1',
                'capabilities': ['read_graph', 'read_vector', 'read_ontology'],
            },
        },
        {
            'jsonrpc': '2.0',
            'id': 2,
            'method': 'cks.host.get_status',
        },
    ]
    child = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    replies = queue.Queue()

    def read():
        try:
            while True:
                line = child.stdout.readline(4 * 1024 * 1024 + 1)
                if not line or len(line) > 4 * 1024 * 1024:
                    break
                replies.put(json.loads(line))
        except (OSError, ValueError):
            pass
        finally:
            replies.put(None)

    reader = threading.Thread(target=read, daemon=True)
    reader.start()
    by_id = {}
    try:
        for req in requests:
            child.stdin.write(canonical(req) + b'\n')
            child.stdin.flush()
            while True:
                reply = replies.get(timeout=30)
                require(reply is not None, 'v2_status_failed')
                if reply.get('id') == req['id']:
                    require('error' not in reply or reply['error'] is None, 'v2_status_failed')
                    by_id[req['id']] = reply
                    break
        child.stdin.close()
        code = child.wait(timeout=10)
        require(code == 0, 'v2_status_failed')
    except (OSError, queue.Empty, subprocess.TimeoutExpired):
        raise Failure('v2_status_failed')
    finally:
        if child.poll() is None:
            child.terminate()
            try:
                child.wait(timeout=5)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait(timeout=5)
        child.stdout.close()
        reader.join(timeout=1)

    hs = by_id.get(1, {}).get('result') or {}
    require(hs.get('protocol') == 'CKS-EXT-1' and hs.get('read_only') is True, 'v2_status_failed')
    snap = by_id.get(2, {}).get('result')
    require(isinstance(snap, dict), 'v2_status_failed')
    return snap


def v2_status(r):
    setup = load_v2_setup(r)
    db_path = _resolve_readable_v2_db(r)
    if db_path is None:
        return {
            'schema_version': 1,
            'stage': 'v2_registered_not_built',
            'engine': 'v2',
            'project_id': r['project_id'],
            'profile_id': r['profile_id'],
            'db_path': str(v2_db_path(r)),
            'exists': False,
            'embedder': setup.get('embedder'),
            'model_name': setup.get('model_name'),
        }
    snap = _rpc_bridge_status(r['binaries']['cks']['path'], db_path)
    view_gen = int(snap.get('view_gen') or 0)
    return {
        'schema_version': 1,
        'stage': 'v2_ready' if view_gen > 0 else 'v2_empty',
        'engine': 'v2',
        'project_id': r['project_id'],
        'profile_id': r['profile_id'],
        'db_path': str(db_path),
        'exists': True,
        'db_bytes': db_path.stat().st_size,
        'view_gen': view_gen,
        'commit_sha': str(snap.get('commit_sha') or ''),
        'files': int(snap.get('files') or 0),
        'symbols': int(snap.get('symbols') or 0),
        'edges': int(snap.get('edges') or 0),
        'vector_chunks': int(snap.get('vector_chunks') or 0),
        'chunk_symbol_links': int(snap.get('chunk_symbol_links') or 0),
        'change_requests': int(snap.get('change_requests') or 0),
        'safety_findings': int(snap.get('safety_findings') or 0),
        'pending_decisions': int(snap.get('pending_decisions') or 0),
        'approved_decisions': int(snap.get('approved_decisions') or 0),
        'suspect_drift_chunks': int(snap.get('suspect_drift_chunks') or 0),
        'embed_model': str(snap.get('embed_model') or ''),
        'embed_dim': int(snap.get('embed_dim') or 0),
    }


def v2_connect(r):
    setup = load_v2_setup(r)
    argv = v2_mcp_argv(r, setup)
    requests = [
        {
            'jsonrpc': '2.0',
            'id': 1,
            'method': 'initialize',
            'params': {
                'protocolVersion': '2024-11-05',
                'capabilities': {},
                'clientInfo': {'name': 'knowledge-manager-v2-doctor', 'version': '0.1'},
            },
        },
        {'jsonrpc': '2.0', 'id': 2, 'method': 'tools/list'},
        {
            'jsonrpc': '2.0',
            'id': 3,
            'method': 'tools/call',
            'params': {'name': 'code_workspace', 'arguments': {'format': 'json'}},
        },
    ]
    child = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    replies = queue.Queue()

    def read():
        try:
            while True:
                line = child.stdout.readline(4 * 1024 * 1024 + 1)
                if not line or len(line) > 4 * 1024 * 1024:
                    break
                replies.put(json.loads(line))
        except (OSError, ValueError):
            pass
        finally:
            replies.put(None)

    reader = threading.Thread(target=read, daemon=True)
    reader.start()
    by_id = {}
    try:
        for req in requests:
            child.stdin.write(canonical(req) + b'\n')
            child.stdin.flush()
            while True:
                reply = replies.get(timeout=30)
                require(reply is not None, 'mcp_unavailable')
                if reply.get('id') == req['id']:
                    require('error' not in reply, 'mcp_unavailable')
                    by_id[req['id']] = reply
                    break
            if req['method'] == 'initialize':
                child.stdin.write(canonical({'jsonrpc': '2.0', 'method': 'notifications/initialized'}) + b'\n')
                child.stdin.flush()
        child.stdin.close()
        code = child.wait(timeout=10)
        require(code == 0, 'mcp_unavailable')
    except queue.Empty:
        raise Failure('mcp_unavailable')
    finally:
        if child.poll() is None:
            child.terminate()
            try:
                child.wait(timeout=5)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait(timeout=5)
        child.stdout.close()
        reader.join(timeout=1)

    tools = {t['name'] for t in by_id[2]['result']['tools']}
    require(V2_REQUIRED_TOOLS <= tools, 'v2_tools_missing')
    ws_res = by_id[3]['result']
    require(not ws_res.get('isError'), 'v2_workspace_failed')
    ws = json.loads(ws_res['content'][0]['text'])
    require((ws.get('view_gen') or 0) > 0, 'v2_workspace_empty')
    return {
        'engine': 'v2',
        'v2_tools': sorted(tools),
        'view_gen': ws.get('view_gen'),
        'transport': 'stdio',
        'EOF_exit_code': code,
        'paid_model_calls': 0,
    }


def v2_serve(r, compat_v1_tools=False, enable_governance_tools=False):
    setup = load_v2_setup(r)
    argv = v2_mcp_argv(
        r,
        setup,
        compat_v1_tools=compat_v1_tools,
        enable_governance_tools=enable_governance_tools,
    )
    os.execv(argv[0], argv)
