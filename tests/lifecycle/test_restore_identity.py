import unittest
from unittest.mock import patch

import restore_identity


class RestoredIdentityTests(unittest.TestCase):
    @patch("restore_identity.guest_identity")
    def test_duplicate_guest_observations_fail_before_disk_check(self, identity):
        first = ("boot-a", "sample-a", "unset")
        for second in (("boot-a", "sample-b", "unset"), ("boot-b", "sample-a", "unset")):
            with self.subTest(second=second):
                identity.side_effect = (first, second)
                with self.assertRaisesRegex(RuntimeError, "duplicate"):
                    restore_identity.validate_pair(object(), object())
        identity.side_effect = (("boot-a", "sample-a", "same"), ("boot-b", "sample-b", "same"))
        with self.assertRaisesRegex(RuntimeError, "machine ID"):
            restore_identity.validate_pair(object(), object())

    @patch("restore_identity.command")
    @patch("restore_identity.guest_identity")
    def test_divergent_writes_must_survive_both_running_guests(self, identity, command):
        identity.side_effect = [("boot-a", "sample-a", "unset"), ("boot-b", "sample-b", "unset")]
        command.side_effect = ["", "", "cross-guest-bytes"]
        with self.assertRaisesRegex(RuntimeError, "private"):
            restore_identity.validate_pair(object(), object())
