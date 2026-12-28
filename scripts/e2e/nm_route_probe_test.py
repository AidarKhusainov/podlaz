import unittest
from unittest.mock import patch

import nm_route_probe as probe


class NaturalConnectivity(unittest.TestCase):
    def test_requires_global_full_and_tun_full_after_physical_full_expires(self):
        full = (4, 4, 3)
        self.assertEqual(probe.classify([full] * 4), "tun-full")
        self.assertEqual(probe.classify([(3, 4, 3)] * 4), "global-limited")
        self.assertEqual(probe.classify([(3, 3, 3)] * 4), "both-limited")
        for stale in [(4, 3, 3), (4, 4, 4), (0, 4, 3), (4, 4, 0), (3, 4, 3)]:
            with self.assertRaises(probe.ProbeError):
                probe.classify([full, full, stale, full])
        with self.assertRaises(probe.ProbeError):
            probe.classify([full])

    def test_routes_must_be_real_and_in_the_expected_table(self):
        for table in ("main", "51820"):
            route = {"dev": "pztun0", "dst": "default", "metric": 1, "table": table}
            self.assertTrue(probe.matches_default(route, table))
            for key, bad in [("metric", 100), ("type", "blackhole"), ("scope", "link"),
                             ("table", "wrong"), ("dev", "host0"), ("dst", "192.0.2.0/24")]:
                self.assertFalse(probe.matches_default({**route, key: bad}, table))

    @patch.object(probe, "run")
    def test_check_bound_dns_link_and_answer_together(self, run):
        run.return_value = "example.com: 192.0.2.1 -- link: pztun0\n"
        probe.scoped_dns("pztun0")
        for answer in ["example.com: 192.0.2.1 -- link: pztun01", "192.0.2.1\n -- link: pztun0",
                       "example.com: 2001:db8::1 -- link: pztun0", "example.com: 192.0.2.1"]:
            run.return_value = answer
            with self.assertRaises(probe.ProbeError):
                probe.scoped_dns("pztun0")

    def test_reject_foreign_guard_even_when_the_name_matches(self):
        source = {"nftables": [{"table": {"handle": 2}}, {"rule": {"handle": 4,
                 "expr": [{"counter": {"packets": 1, "bytes": 50}}, {"drop": None}]}}]}
        changed = {"nftables": [{"table": {"handle": 2}}, {"rule": {"handle": 4,
                 "expr": [{"counter": {"packets": 2, "bytes": 100}}, {"drop": None}]}}]}
        self.assertEqual(probe.signature(source), probe.signature(changed))
        changed["nftables"][1]["rule"]["handle"] = 5
        self.assertNotEqual(probe.signature(source), probe.signature(changed))


if __name__ == "__main__":
    unittest.main()
