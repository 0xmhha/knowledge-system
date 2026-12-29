"""Build job records must reach a terminal state however the bridge stops."""
import fcntl
import importlib
import json
import os
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / 'plugins/knowledge-manager/scripts'))
bridge = importlib.import_module('v2_maintenance_bridge')

PROJECT = 'project'
PROFILE = 'profile'
DIGEST = '0' * 64
WAIT_SECONDS = 10
SLOW_BUILD = '#!/bin/sh\necho started > "$(dirname "$0")/started"\nexec sleep 30\n'


class BridgeJobTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix='ks-bridge-jobs-')
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.binary = self.root / 'cks'
        self.binary.write_text(SLOW_BUILD)
        self.binary.chmod(0o700)
        self.config = self.root / 'cks.json'
        entry = {'id': PROFILE, 'project_id': PROJECT, 'allowed_activation': ['hold_for_review']}
        self.config.write_text(json.dumps({'maintenance': {'profiles': [entry]}}))

    def server(self):
        server = bridge.MaintenanceServer(str(self.binary), self.config, self.root / 'state', self.root / 'dataset')
        self.addCleanup(server.close)
        profile = {'source_pin': {'snapshot_id': DIGEST}, 'input_digest': DIGEST, 'embedding_digest': DIGEST,
                   'profile_digest': DIGEST, 'observed_base': {'state': 'absent'}}
        patcher = patch.object(server, '_compute_profile', return_value=(profile, {'src': str(self.root)}))
        patcher.start()
        self.addCleanup(patcher.stop)
        return server

    def request(self, key='key-1'):
        return {'schema_version': 1, 'project_id': PROJECT, 'profile_id': PROFILE, 'profile_digest': DIGEST,
                'source_pin': {'snapshot_id': DIGEST}, 'input_digest': DIGEST, 'embedding_digest': DIGEST,
                'base': {'state': 'absent'}, 'new_version': 'v1', 'activation': 'hold_for_review',
                'idempotency_key': key, 'deadline_seconds': 60}

    def scope(self, job):
        return {'schema_version': 1, 'project_id': PROJECT, 'profile_id': PROFILE, 'job_id': job['job_id']}

    def stored(self, server, job):
        return server._load_jobs(PROFILE)[job['job_id']]

    def wait_for(self, condition):
        end = time.monotonic() + WAIT_SECONDS
        while not condition():
            self.assertLess(time.monotonic(), end, 'condition not reached in time')
            time.sleep(0.01)

    def abandon(self, server, job):
        """Leave the record a killed bridge leaves: running, with nobody behind it."""
        self.wait_for(lambda: job['job_id'] in server.procs)
        server.close()
        jobs = server._load_jobs(PROFILE)
        jobs[job['job_id']] = dict(job)
        server._save_jobs(PROFILE, jobs)

    def assert_interrupted(self, record, before):
        self.assertEqual((record['state'], record['terminal'], record['activated']), ('failed', True, False))
        self.assertEqual(record['error']['code'], 'build_interrupted')
        self.assertGreater(record['revision'], before['revision'])

    def test_close_returns_only_after_the_interrupted_build_is_recorded(self):
        server = self.server()
        save = server._save_jobs

        def slow_save(profile_id, jobs):
            time.sleep(0.3)
            save(profile_id, jobs)

        job = server.build(self.request())
        self.wait_for(lambda: (self.root / 'started').exists())
        with patch.object(server, '_save_jobs', side_effect=slow_save):
            server.close()
        self.assert_interrupted(self.stored(server, job), job)

    def test_close_before_the_build_process_starts_does_not_start_it(self):
        server = self.server()
        with patch.object(bridge.threading.Thread, 'start', autospec=True) as start:
            job = server.build(self.request())
        thread = start.call_args.args[0]
        server.closing = True
        thread.run()
        self.assertFalse((self.root / 'started').exists())
        self.assert_interrupted(self.stored(server, job), job)

    def test_next_bridge_settles_a_job_whose_owner_is_gone(self):
        first = self.server()
        job = first.build(self.request())
        self.abandon(first, job)
        for name, observe in (('status', lambda s: s.status(self.scope(job))), ('replay', lambda s: s.build(self.request()))):
            with self.subTest(name):
                self.assert_interrupted(observe(self.server()), job)
        self.assert_interrupted(self.stored(first, job), job)

    def test_job_owned_by_a_live_bridge_is_left_running(self):
        owner = self.server()
        job = owner.build(self.request())
        self.assertEqual(self.server().status(self.scope(job)), job)
        self.assertEqual(self.stored(owner, job), job)

    def test_orphaned_build_process_still_owns_its_job(self):
        owner = self.server()
        job = owner.build(self.request())
        self.wait_for(lambda: job['job_id'] in owner.procs)
        # Closing the bridge's own descriptor is what its death does; the build
        # process keeps the lock through the descriptor it inherited.
        os.close(owner.owner_locks.pop(job['job_id']))
        self.assertEqual(self.server().status(self.scope(job)), job)

    def test_cancel_before_the_build_process_starts_does_not_start_it(self):
        server = self.server()
        with patch.object(bridge.threading.Thread, 'start', autospec=True) as start:
            job = server.build(self.request())
        canceled = server.cancel(self.scope(job))['status']
        start.call_args.args[0].run()
        self.assertFalse((self.root / 'started').exists())
        self.assertEqual(self.stored(server, job), canceled)
        self.assertEqual(canceled['state'], 'canceled')

    def test_unstartable_build_binary_fails_the_job(self):
        server = self.server()
        self.binary.unlink()
        job = server.build(self.request())
        self.wait_for(lambda: self.stored(server, job)['terminal'])
        record = self.stored(server, job)
        self.assertEqual((record['state'], record['error']['code']), ('failed', 'build_failed'))

    def test_finished_job_leaves_no_lock_file(self):
        server = self.server()
        job = server.build(self.request())
        server.cancel(self.scope(job))
        server.close()
        self.assertEqual(list((self.root / 'state/native-jobs').glob('*.lock')), [])

    def test_lock_is_exclusive_between_descriptors(self):
        owner = self.server()
        job = owner.build(self.request())
        descriptor = os.open(owner._lock_file(job['job_id']), os.O_RDONLY)
        self.addCleanup(os.close, descriptor)
        with self.assertRaises(BlockingIOError):
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)


if __name__ == '__main__':
    unittest.main(verbosity=2)
