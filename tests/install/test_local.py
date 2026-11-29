"""Offline tests for installer integrity failures, layout, and duplicate tool entries."""
import hashlib
import importlib.util
import io
from pathlib import Path
import tarfile
import tempfile
import unittest

script = Path(__file__).resolve().parents[2] / "scripts/install-local.py"
spec = importlib.util.spec_from_file_location("hypercore_local_install", script)
installer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(installer)


class InstallTests(unittest.TestCase):
    def test_digest_is_checked_before_install(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)
            source = p / "source"
            source.write_bytes(b"local build")
            with self.assertRaisesRegex(ValueError, "Checksum mismatch"):
                installer.verified(source, None, "a" * 64, p/"bad")
            installer.verified(source, None, hashlib.sha256(b"local build").hexdigest(), p/"good")
            self.assertEqual(source.read_bytes(), (p/"good").read_bytes())

    def test_bundle_entries(self):
        for variant in ("valid", "missing", "duplicate", "symlink"):
            with self.subTest(variant=variant), tempfile.TemporaryDirectory() as tmp:
                p = Path(tmp)
                archive = p/"bundle.tar.gz"
                with tarfile.open(archive, "w:gz") as tar:
                    for name in sorted(installer.BINARIES):
                        if variant == "missing" and name == "runc":
                            continue
                        member = tarfile.TarInfo(f"hypercore/bin/{name}")
                        if variant == "symlink" and name == "runc":
                            member.type = tarfile.SYMTYPE
                            member.linkname = "../outside"
                            tar.addfile(member)
                        else:
                            member.size = 4
                            tar.addfile(member, io.BytesIO(b"test"))
                        if variant == "duplicate" and name == "runc":
                            tar.addfile(member, io.BytesIO(b"test"))
                    extra = tarfile.TarInfo("../outside")
                    tar.addfile(extra)
                dest = p/"tools"
                dest.mkdir()
                if variant == "valid":
                    installer.install_tools(archive, dest)
                    self.assertEqual({f.name for f in dest.iterdir()}, installer.BINARIES)
                else:
                    with self.assertRaises(ValueError):
                        installer.install_tools(archive, dest)
                self.assertFalse((p/"outside").exists())


if __name__ == "__main__":
    unittest.main()
