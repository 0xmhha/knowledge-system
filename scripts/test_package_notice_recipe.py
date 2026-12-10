"""Native attribution recipe must not silently describe different source bytes."""
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

SPEC = importlib.util.spec_from_file_location('package_host', Path(__file__).with_name('package-host.py'))
HOST = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(HOST)


class NativeRecipeTests(unittest.TestCase):
    def test_current_installation_guide_is_copied_and_hashed(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp); stage = root / 'stage'; stage.mkdir()
            guide = root / 'docs/INSTALLATION.md'; guide.parent.mkdir()
            guide.write_text('Current extracted package instructions\n')
            original = HOST.ROOT; HOST.ROOT = root
            self.addCleanup(setattr, HOST, 'ROOT', original)
            metadata = HOST.copy_installation_guide(stage)
            self.assertEqual((stage / 'INSTALLATION.md').read_bytes(), guide.read_bytes())
            self.assertEqual(metadata, {'source': 'docs/INSTALLATION.md', 'sha256': HOST.digest(guide)})

    def test_obsolete_pilot_does_not_replace_missing_current_guide(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp); stage = root / 'stage'; stage.mkdir()
            old = root / 'docs/spec-driven/INSTALLATION-PILOT.md'; old.parent.mkdir(parents=True)
            old.write_text('Superseded report')
            original = HOST.ROOT; HOST.ROOT = root
            self.addCleanup(setattr, HOST, 'ROOT', original)
            with self.assertRaises(FileNotFoundError):
                HOST.copy_installation_guide(stage)

    def test_go_toolchain_notice_recipe_collects_root_and_vendor_licenses(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp); cache = root / 'cache'; go = root / 'go'
            (go / 'src/vendor/example').mkdir(parents=True)
            (go / 'LICENSE').write_bytes(b'Go notice')
            (go / 'src/vendor/example/LICENSE').write_bytes(b'vendor notice')
            original_root = HOST.ROOT; HOST.ROOT = root
            self.addCleanup(setattr, HOST, 'ROOT', original_root)
            modules = 'dep modernc.org/sqlite v1.54.0'
            assets = HOST.supplementary_notices(modules, cache, go)
            self.assertEqual(len(assets), 1)
            self.assertEqual(assets[0][0], 'go-toolchain-runtime-and-vendor-notices')
            self.assertEqual(assets[0][2], ['LICENSE', 'src/vendor/example/LICENSE'])
            self.assertEqual(HOST.BINARIES, ('ckg', 'ckv', 'cks', 'cks-viewer'))


if __name__ == '__main__':
    unittest.main()
