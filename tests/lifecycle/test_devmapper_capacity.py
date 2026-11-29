import unittest

from devmapper_capacity import parse_thinpool, require_capacity, required_data_bytes


class DeviceMapperCapacityTests(unittest.TestCase):
    def test_converts_kernel_status_blocks_using_table_sector_size(self):
        status = "0 1024000 thin-pool 7 10/1024 7812/7812 - rw discard_passdown queue_if_no_space -\n"
        table = "0 1024000 thin-pool 7:1 7:2 128 32768 1 skip_block_zeroing\n"
        info = parse_thinpool(status, table)
        self.assertEqual(511_967_232, info["total_bytes"])
        self.assertEqual(0, info["free_bytes"])

    def test_reserves_quarter_headroom_for_requested_guest_drives(self):
        status = "0 1024000 thin-pool 7 10/1024 100/1000 - rw discard_passdown queue_if_no_space -\n"
        table = "0 1024000 thin-pool 7:1 7:2 128 32768 1 skip_block_zeroing\n"
        info = parse_thinpool(status, table)
        self.assertEqual(50_000_000, required_data_bytes(1, 40_000_000))
        self.assertEqual(50_000_000, require_capacity(info, 1, 40_000_000))
        with self.assertRaisesRegex(ValueError, "at least 100000000 bytes"):
            require_capacity(info, 2, 40_000_000)

    def test_refuses_already_exhausted_pool(self):
        status = "0 1024000 thin-pool 7 10/1024 7812/7812 - out_of_data_space queue_if_no_space -\n"
        table = "0 1024000 thin-pool 7:1 7:2 128 32768 1 skip_block_zeroing\n"
        with self.assertRaisesRegex(ValueError, "out of data space"):
            parse_thinpool(status, table)


if __name__ == "__main__":
    unittest.main()
