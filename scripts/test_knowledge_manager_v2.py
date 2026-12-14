"""CKS v2 single-DB lifecycle tests for plugins/knowledge-manager.

Exercises real bin/cks and bin/ckg binaries end-to-end:
- v2 registration (schema v1 registration.json preserved, --vector-bin optional)
- v2-status before/after sync (read-only SQLite inspection, zero WAL/SHM creation)
- v2-sync cold build and incremental reindex preserving quarantined
  pending_decisions and approved human_verified decision chunks
- doctor --connect verifying all 7 CKS v2 tools + code_workspace over stdio
- refusal on v1 registrations (v2_engine_required) and foreign dataset owners
- post_commit_hook.sh manager registration path (log-only, no ckg/cks in PATH)
"""
import ast
import importlib.util
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
MANAGER = ROOT / 'plugins/knowledge-manager/scripts/manager.py'
HOOK = ROOT / 'plugins/knowledge-manager/scripts/post_commit_hook.sh'
CKS_BIN = ROOT / 'bin/cks'
CKG_BIN = ROOT / 'bin/ckg'


def run_git(repo, *args):
    proc = subprocess.run(['git', '-C', str(repo), *args], capture_output=True, text=True, check=True)
    return proc.stdout.strip()


def run_manager(*args, expect_ok=True):
    proc = subprocess.run([sys.executable, str(MANAGER), *args], capture_output=True, text=True, timeout=180)
    if expect_ok:
        if proc.returncode != 0:
            raise AssertionError(f'manager {args} failed ({proc.returncode}): stdout={proc.stdout} stderr={proc.stderr}')
        return json.loads(proc.stdout)
    return proc


class KnowledgeManagerV2Tests(unittest.TestCase):
    def setUp(self):
        if not CKS_BIN.is_file() or not CKG_BIN.is_file():
            self.skipTest('bin/cks and bin/ckg required (run make build-bins)')
        temp = tempfile.TemporaryDirectory(prefix='ks-manager-v2-', dir=str(Path(tempfile.gettempdir()).resolve()))
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.source = self.root / 'repo'
        self.source.mkdir()
        (self.source / 'go.mod').write_text('module example.com/demo\n\ngo 1.22\n')
        (self.source / 'calc.go').write_text(
            'package demo\n\n// Compute calculates a deterministic score.\nfunc Compute(x int) int { return x * 2 }\n'
        )
        run_git(self.source, 'init', '-q')
        run_git(self.source, 'add', '-A')
        run_git(self.source, '-c', 'user.email=test@example.com', '-c', 'user.name=Test',
                '-c', 'commit.gpgsign=false', 'commit', '-q', '-m', 'feat: add Compute')
        self.dataset = self.root / 'dataset'
        self.state = self.root / 'state'

    def _register_v2(self, project_id=None, dataset=None, state=None):
        cmd = [
            'register',
            '--engine', 'v2',
            '--source', str(self.source),
            '--dataset', str(dataset or self.dataset),
            '--state-dir', str(state or self.state),
            '--source-mode', 'committed',
            '--embedder', 'hash',
            '--model-name', 'local-hash-v1',
            '--cks-bin', str(CKS_BIN),
            '--graph-bin', str(CKG_BIN),
            # --vector-bin intentionally omitted to verify optional v2 behavior.
        ]
        if project_id:
            cmd += ['--project-id', project_id]
        return run_manager(*cmd)

    def test_v2_full_lifecycle_preserves_governance_and_connects_mcp(self):
        # 1. Register v2 without creating dataset or mutating source.
        source_before = {p.name: p.read_bytes() for p in self.source.iterdir() if p.is_file()}
        reg = self._register_v2(project_id='demo-v2')
        reg_file = reg['registration_file']
        self.assertEqual(reg['stage'], 'registered_not_built')
        self.assertEqual(reg['engine'], 'v2')
        self.assertFalse(self.dataset.exists())
        self.assertEqual(source_before, {p.name: p.read_bytes() for p in self.source.iterdir() if p.is_file()})

        setup_cfg = json.loads((self.state / 'setup.json').read_text())
        self.assertEqual(setup_cfg['engine'], 'v2')
        self.assertEqual(setup_cfg['embedder'], 'hash')

        # 2. Doctor and v2-status before build.
        doc_before = run_manager('doctor', '--registration', reg_file)
        self.assertEqual(doc_before['engine'], 'v2')
        self.assertFalse(doc_before['v2_db_exists'])

        status_before = run_manager('v2-status', '--registration', reg_file)
        self.assertEqual(status_before['stage'], 'v2_registered_not_built')
        self.assertFalse(status_before['exists'])

        # 3. Cold v2-sync creates graph_v2.db and stamps .maintenance-project.json ownership.
        sync1 = run_manager('v2-sync', '--registration', reg_file)
        self.assertEqual(sync1['stage'], 'v2_synced')
        self.assertEqual(sync1['engine'], 'v2')
        self.assertFalse(sync1['auto_promoted_decisions'])
        self.assertFalse(sync1['source_modified'])
        db_path = Path(sync1['db_path'])
        self.assertTrue(db_path.is_file())
        owner = json.loads((self.dataset / '.maintenance-project.json').read_text())
        self.assertEqual(owner['project_id'], 'demo-v2')

        # 4. v2-status reports ready stats and creates no WAL/SHM sidecars.
        status1 = run_manager('v2-status', '--registration', reg_file)
        self.assertEqual(status1['stage'], 'v2_ready')
        self.assertGreaterEqual(status1['view_gen'], 1)
        self.assertGreaterEqual(status1['files'], 1)
        self.assertGreaterEqual(status1['symbols'], 1)
        self.assertGreaterEqual(status1['vector_chunks'], 1)
        self.assertEqual(status1['embed_model'], 'local-hash-256')
        self.assertEqual(status1['embed_dim'], 256)
        self.assertFalse(any(p.name.endswith(('-wal', '-shm')) for p in self.dataset.iterdir()))

        # 5. Seed a quarantined pending decision + an approved human_verified decision,
        # commit a code change, and run incremental v2-sync to prove governance preservation.
        conn = sqlite3.connect(db_path)
        conn.execute(
            "INSERT INTO pending_decisions (decision_id, title, body_text, status, created_at) "
            "VALUES ('dec-pending-1', 'Pending cap', 'Do not exceed 100', 'pending', 1000)"
        )
        conn.execute(
            "INSERT INTO vector_chunks (chunk_id, source_kind, language, title, body_text, verified, created_at, "
            "embed_model, dims, vec_f32, valid_from, recorded_at, author_type, drift_status) "
            "VALUES ('decision:approved-1', 'decision', 'go', 'Approved rule', 'Keep Compute pure', 1, 1000, "
            "'local-hash-256', 256, zeroblob(1024), 1000, 1000, 'human_verified', 'fresh')"
        )
        conn.commit()
        conn.close()

        (self.source / 'calc.go').write_text(
            'package demo\n\n// Compute calculates a deterministic score.\n'
            'func Compute(x int) int { return x * 3 }\n\n'
            '// Extra adds a second helper.\nfunc Extra(x int) int { return Compute(x) + 1 }\n'
        )
        run_git(self.source, 'add', 'calc.go')
        run_git(self.source, '-c', 'user.email=test@example.com', '-c', 'user.name=Test',
                '-c', 'commit.gpgsign=false', 'commit', '-q', '-m', 'feat: add Extra')

        sync2 = run_manager('v2-sync', '--registration', reg_file)
        self.assertTrue(sync2['incremental'])
        self.assertFalse(sync2['auto_promoted_decisions'])

        status2 = run_manager('v2-status', '--registration', reg_file)
        self.assertGreater(status2['view_gen'], status1['view_gen'])
        self.assertEqual(status2['pending_decisions'], 1)
        self.assertEqual(status2['approved_decisions'], 1)

        # 6. doctor --connect starts pinned `cks mcp --engine=v2` and verifies all 7 v2 tools + code_workspace.
        doc_conn = run_manager('doctor', '--registration', reg_file, '--connect')
        self.assertTrue(doc_conn['v2_db_exists'])
        conn_info = doc_conn['connection']
        self.assertEqual(conn_info['engine'], 'v2')
        self.assertEqual(conn_info['EOF_exit_code'], 0)
        self.assertEqual(conn_info['view_gen'], status2['view_gen'])
        self.assertTrue({
            'code_locate', 'code_context', 'code_flow', 'code_impact',
            'code_verify_logic', 'code_rationale', 'code_workspace',
        }.issubset(set(conn_info['v2_tools'])))

        # 7. post_commit_hook.sh with CKS_MANAGER_REGISTRATION works even when ckg/cks are not in PATH.
        hook_log = self.state / 'post-commit.log'
        env = {
            'PATH': '/usr/bin:/bin',
            'CKS_MANAGER_REGISTRATION': reg_file,
            'CKS_AUTO_REINDEX': '0',
            'CKS_HOOK_LOG': str(hook_log),
        }
        hook_proc = subprocess.run(['sh', str(HOOK)], cwd=str(self.source), env=env, capture_output=True, text=True, timeout=30)
        self.assertEqual(hook_proc.returncode, 0, hook_proc.stderr)
        self.assertTrue(hook_log.is_file())
        self.assertIn('calc.go', hook_log.read_text())

    def test_v2_refuses_v1_registration_and_foreign_dataset(self):
        # 1. Explicit --engine v1 is rejected at registration with engine_removed.
        v1_cli = run_manager(
            'register', '--engine', 'v1',
            '--source', str(self.source),
            '--dataset', str(self.root / 'v1-cli-ds'),
            '--state-dir', str(self.root / 'v1-cli-state'),
            '--source-mode', 'committed',
            '--embedder', 'hash',
            '--cks-bin', str(CKS_BIN),
            '--graph-bin', str(CKG_BIN),
            expect_ok=False,
        )
        self.assertEqual(v1_cli.returncode, 2)
        self.assertEqual(json.loads(v1_cli.stderr)['code'], 'engine_removed')

        # 2. Registering WITHOUT --engine defaults to v2, runs doctor/v2-sync/v2-status/doctor --connect.
        def_state = self.root / 'default-state'
        def_ds = self.root / 'default-dataset'
        def_reg = run_manager(
            'register',
            '--source', str(self.source),
            '--dataset', str(def_ds),
            '--state-dir', str(def_state),
            '--source-mode', 'committed',
            '--embedder', 'hash',
            '--cks-bin', str(CKS_BIN),
            '--graph-bin', str(CKG_BIN),
        )
        self.assertEqual(def_reg['engine'], 'v2')
        def_setup = json.loads((def_state / 'setup.json').read_text())
        self.assertEqual(def_setup['engine'], 'v2')
        doc_def = run_manager('doctor', '--registration', def_reg['registration_file'])
        self.assertEqual(doc_def['engine'], 'v2')
        sync_def = run_manager('v2-sync', '--registration', def_reg['registration_file'])
        self.assertEqual(sync_def['stage'], 'v2_synced')
        doc_conn = run_manager('doctor', '--registration', def_reg['registration_file'], '--connect')
        self.assertEqual(doc_conn['engine'], 'v2')
        self.assertEqual(doc_conn['connection']['engine'], 'v2')

        # 3. Missing `engine` in legacy setup.json defaults to v2, whereas explicit `engine: v1` is refused by v2-sync / v2-status.
        spec = importlib.util.spec_from_file_location('km_manager_test_helper', str(MANAGER))
        km_mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(km_mod)

        def resign_setup(state_dir, mutator):
            setup_path = state_dir / 'setup.json'
            reg_path = state_dir / 'registration.json'
            setup_obj = json.loads(setup_path.read_text())
            mutator(setup_obj)
            setup_path.unlink()
            km_mod.write_new(setup_path, setup_obj)
            envelope = json.loads(reg_path.read_text())
            payload = envelope['registration']
            payload['files']['setup.json'] = km_mod.file_hash(setup_path)
            reg_path.unlink()
            km_mod.write_new(reg_path, {'registration': payload, 'checksum': km_mod.digest(payload)})

        # 3a. Legacy setup.json lacking `engine` defaults to v2 cleanly.
        resign_setup(def_state, lambda cfg: cfg.pop('engine', None))
        doc_legacy = run_manager('doctor', '--registration', def_reg['registration_file'], '--connect')
        self.assertEqual(doc_legacy['engine'], 'v2')
        self.assertEqual(doc_legacy['connection']['engine'], 'v2')
        status_legacy = run_manager('v2-status', '--registration', def_reg['registration_file'])
        self.assertEqual(status_legacy['engine'], 'v2')

        # 3b. Legacy setup.json explicitly marked `engine: v1` is rejected by v2-sync / v2-status.
        v1_state = self.root / 'v1-state'
        v1_ds = self.root / 'v1-dataset'
        v1_reg = run_manager(
            'register',
            '--source', str(self.source),
            '--dataset', str(v1_ds),
            '--state-dir', str(v1_state),
            '--source-mode', 'committed',
            '--embedder', 'mock',
            '--model-name', 'mock',
            '--cks-bin', str(CKS_BIN),
            '--graph-bin', str(CKG_BIN),
            '--vector-bin', str(CKG_BIN),
        )
        resign_setup(v1_state, lambda cfg: cfg.__setitem__('engine', 'v1'))
        for op in ('v2-sync', 'v2-status'):
            proc = run_manager(op, '--registration', v1_reg['registration_file'], expect_ok=False)
            self.assertEqual(proc.returncode, 2)
            self.assertEqual(json.loads(proc.stderr)['code'], 'v2_engine_required')

        # 4. Foreign dataset owner cannot be adopted by v2 registration.
        foreign_ds = self.root / 'foreign-ds'
        foreign_ds.mkdir()
        (foreign_ds / '.maintenance-project.json').write_text(json.dumps({'schema_version': 1, 'project_id': 'other-owner'}))
        proc = run_manager(
            'register', '--engine', 'v2',
            '--source', str(self.source),
            '--dataset', str(foreign_ds),
            '--state-dir', str(self.root / 'foreign-state'),
            '--project-id', 'my-v2',
            '--source-mode', 'committed',
            '--embedder', 'hash',
            '--cks-bin', str(CKS_BIN),
            '--graph-bin', str(CKG_BIN),
            expect_ok=False,
        )
        self.assertEqual(proc.returncode, 2)
        self.assertEqual(json.loads(proc.stderr)['code'], 'project_mismatch')

    def test_v2_no_sqlite3_imports_in_knowledge_manager(self):
        plugin_dir = ROOT / 'plugins/knowledge-manager'
        py_files = sorted(plugin_dir.rglob('*.py'))
        self.assertTrue(py_files, 'expected Python files under plugins/knowledge-manager')
        for py_file in py_files:
            src = py_file.read_text(encoding='utf-8')
            self.assertNotIn('sqlite3', src, f'{py_file} must not reference sqlite3 (use CKS-EXT-1)')
            tree = ast.parse(src, filename=str(py_file))
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    for alias in node.names:
                        self.assertNotEqual(alias.name.split('.')[0], 'sqlite3', f'{py_file} imports sqlite3')
                elif isinstance(node, ast.ImportFrom):
                    mod = (node.module or '').split('.')[0]
                    self.assertNotEqual(mod, 'sqlite3', f'{py_file} imports from sqlite3')


if __name__ == '__main__':
    unittest.main()
