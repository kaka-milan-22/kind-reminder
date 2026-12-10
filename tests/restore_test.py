"""Exercise the actual restore script with a synthetic archive and local decrypt stub."""
import io
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest

RESTORE = Path(__file__).resolve().parents[1] / "restore.sh"


class RestoreTest(unittest.TestCase):
    def restore(self, members, ok):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            archive = root / "input.enc"
            with tarfile.open(archive, "w:gz") as tar:
                for name, kind in members:
                    member = tarfile.TarInfo(name)
                    member.type = kind
                    member.mode = 0o777
                    member.linkname = "../outside" if kind == tarfile.SYMTYPE else ""
                    tar.addfile(member, io.BytesIO())
            stub = root / "decrypt-stub"
            stub.write_text('#!/bin/bash\nwhile [[ "$1" != -- ]]; do shift; done\nshift\ncp "$4" "$6"\n')
            stub.chmod(0o700)
            result = subprocess.run(["bash", RESTORE, archive], capture_output=True,
                                    env={"PATH": os.defpath, "HOME": temp, "TMPDIR": temp,
                                         "ALICE_BIN": str(stub), "ENCIPHERR_BIN": str(stub)})
            self.assertEqual(result.returncode == 0, ok, result.stderr)
            self.assertEqual(list(root.glob("kr-restore-work.*")), [])
            outputs = list(root.glob("kr-restored.*"))
            self.assertEqual(len(outputs), int(ok))
            if ok:
                self.assertEqual(outputs[0].stat().st_mode & 0o777, 0o700)
                db = outputs[0] / "kind-reminder/reminder.db"
                self.assertEqual(db.stat().st_mode & 0o777, 0o600)
            self.assertFalse((root / "outside").exists())

    def test_private_restore(self):
        self.restore([("kind-reminder/reminder.db", tarfile.REGTYPE)], True)

    def test_reject_links_traversal_and_duplicates(self):
        db = ("kind-reminder/reminder.db", tarfile.REGTYPE)
        for members in [[(db[0], tarfile.SYMTYPE)], [(db[0], tarfile.LNKTYPE)],
                        [("kind-reminder/../../outside", tarfile.REGTYPE)], [db, db]]:
            with self.subTest(members=members):
                self.restore(members, False)


if __name__ == "__main__":
    unittest.main()
