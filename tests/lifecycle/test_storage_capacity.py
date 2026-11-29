import unittest

from storage_capacity import require_filesystem_capacity, required_filesystem_bytes


class StorageCapacityTests(unittest.TestCase):
    def test_accounts_for_guest_drive_snapshots_and_headroom(self):
        required = required_filesystem_bytes(100, 512 << 20, 512)
        self.assertEqual(125 << 30, required)
        info = {"free_bytes": required, "total_bytes": required * 2}
        self.assertEqual(required, require_filesystem_capacity(info, 100, 512 << 20, 512))

    def test_rejects_insufficient_host_filesystem_space(self):
        info = {"free_bytes": (125 << 30) - 1, "total_bytes": 200 << 30}
        with self.assertRaisesRegex(ValueError, "requires at least"):
            require_filesystem_capacity(info, 100, 512 << 20, 512)


if __name__ == "__main__":
    unittest.main()
