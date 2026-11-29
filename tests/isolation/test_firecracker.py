import unittest
from unittest.mock import patch

from firecracker import peer_neighbor_ready, peer_proxy_neighbor, require_drop, wget_verdict


class DenialEvidenceTest(unittest.TestCase):
    def test_denial_requires_observed_syn_and_runtime_drop(self):
        require_drop("blocked", {"before": 2, "after": 0})
        for result, counters in (
            ("open", {"before": 1, "after": 0}),
            ("blocked", {"before": 0, "after": 0}),
            ("blocked", {"before": 2, "after": 1}),
            ("blocked", {"after": 0}),
            ("blocked", {"before": 1}),
            ("curl=1", {"before": 1, "after": 0}),
        ):
            with self.subTest(result=result, counters=counters):
                with self.assertRaises(RuntimeError):
                    require_drop(result, counters)

class PeerProxyTest(unittest.TestCase):
    @patch("firecracker.run")
    def test_removes_only_new_fixture_entry_on_failure(self, run):
        peer = "10.88.0.20"
        run.side_effect = ['[{"dev": "vethpeer"}]', "", "", ""]
        with self.assertRaisesRegex(RuntimeError, "fixture failed"):
            with peer_proxy_neighbor("vethsource", peer):
                raise RuntimeError("fixture failed")
        for index, verb in ((2, "add"), (3, "del")):
            self.assertEqual(run.call_args_list[index].args,
                             ("ip", "-4", "neigh", verb, "proxy", peer, "dev", "vethsource"))

    @patch("firecracker.run")
    def test_preserves_preexisting_neighbor(self, run):
        peer = "10.88.0.20"
        run.side_effect = ['[{"dev": "vethpeer"}]', peer + " dev vethsource proxy\n"]
        with peer_proxy_neighbor("vethsource", peer):
            pass
        self.assertEqual(run.call_count, 2)

class WgetStatusTest(unittest.TestCase):
    def test_only_known_network_and_timeout_statuses_count(self):
        self.assertEqual(wget_verdict("M0_WGET_STATUS=0"), "open")
        for status in (1, 143, 124):
            self.assertEqual(wget_verdict(f"M0_WGET_STATUS={status}"), "blocked")
        for unexpected in ("M0_WGET_STATUS=127", "M0_WGET_STATUS=137", "", "Terminated\nblocked",
                           "M0_WGET_STATUS=0\nM0_WGET_STATUS=143"):
            with self.subTest(record=unexpected), self.assertRaises(RuntimeError):
                wget_verdict(unexpected)

class PeerNeighborReadinessTest(unittest.TestCase):
    def test_waits_for_correct_resolved_peer_on_guest_interface(self):
        ip, mac = "10.88.0.2", "02:00:00:00:00:01"
        entry = f"{ip} dev eth0 lladdr {mac}"
        self.assertTrue(peer_neighbor_ready(entry + " REACHABLE", ip, mac))
        self.assertTrue(peer_neighbor_ready(entry + " STALE", ip, mac))
        self.assertTrue(peer_neighbor_ready(f"{ip} lladdr {mac} ref 1 used 0/0/0 probes 4 REACHABLE", ip, mac))
        for pending in ("", f"{ip} dev eth0 INCOMPLETE", f"{ip} dev eth0 FAILED",
                        entry.replace(mac, "02:00:00:00:00:02") + " REACHABLE",
                        entry.replace("eth0", "other") + " REACHABLE"):
            with self.subTest(entry=pending):
                self.assertFalse(peer_neighbor_ready(pending, ip, mac))


class RouterAdvertisementTest(unittest.TestCase):
    def test_announces_one_autonomous_prefix_from_the_host_mac(self):
        from firecracker import router_advertisement
        packet = router_advertisement("02:00:00:00:00:01", "2001:db8:12::/64")
        self.assertEqual(packet[0], 134)                      # ICMPv6 Router Advertisement
        self.assertEqual(int.from_bytes(packet[6:8], "big"), 600)  # default-router lifetime
        self.assertEqual(packet[16:24], bytes.fromhex("0101020000000001"))  # source link-layer
        self.assertEqual(packet[24:28], bytes((3, 4, 64, 0xC0)))  # prefix info: /64, on-link+autonomous
        self.assertEqual(packet[40:56], bytes.fromhex("20010db8001200000000000000000000"))
        with self.assertRaises(ValueError):
            router_advertisement("02:00:00:00:00:01", "2001:db8::/48")
