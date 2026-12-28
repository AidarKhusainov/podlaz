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
    def test_inventory_keeps_unfiltered_device_identity(self, run):
        run.return_value = '[{"dev":"host0","dst":"default","metric":100},' \
                           '{"dev":"pztun0","dst":"default","metric":1}]'
        self.assertTrue(probe.has_tun_default("main"))
        self.assertNotIn("dev", run.call_args.args)
        for body in ['[{"dst":"default","metric":1}]',
                     '[{"dev":"pztun0","dst":"default","metric":1},'
                     '{"dev":"pztun0","dst":"default","metric":2}]']:
            run.return_value = body
            self.assertFalse(probe.has_tun_default("main"))

    @patch.object(probe, "run")
    def test_check_bound_dns_link_and_answer_together(self, run):
        run.return_value = "example.com: 192.0.2.1 -- link: pztun0\n"
        probe.scoped_dns("pztun0")
        for answer in ["example.com: 192.0.2.1 -- link: pztun01", "192.0.2.1\n -- link: pztun0",
                       "example.com: 2001:db8::1 -- link: pztun0", "example.com: 192.0.2.1"]:
            run.return_value = answer
            with self.assertRaises(probe.ProbeError):
                probe.scoped_dns("pztun0")

    def test_l3_activation_requires_exact_active_profile_and_external_tun(self):
        identity = "c745fb00-24d2-48bc-8558-56c06063d1a2"
        exact = f"{identity}:probe-l3:tun:pztun0"
        self.assertTrue(probe.owns_active_l3(exact, identity))
        for bad in ["", exact.replace("probe-l3", "foreign"), exact.replace("pztun0", "pztun1"),
                    exact + "\n" + exact, exact + "\nforeign:other:tun:pztun0",
                    exact.replace(identity, "other")]:
            self.assertFalse(probe.owns_active_l3(bad, identity))

    @patch.object(probe, "verify_child_link")
    @patch.object(probe, "active_l3", return_value=True)
    @patch.object(probe, "l3_profiles", side_effect=[[], ["test-id:probe-l3:tun"]])
    @patch.object(probe, "uuid4", return_value="test-id")
    @patch.object(probe, "run")
    def test_gatewayless_nm_route_explicitly_requests_global_scope(self, run, *_):
        self.assertEqual(probe.activate_l3(None, 9, ["192.0.2.2"]), "test-id")
        add = run.call_args_list[0].args
        self.assertEqual(add[add.index("ipv4.routes") + 1], "0.0.0.0/0 scope=0 table=254")
        self.assertEqual(add[add.index("ipv4.route-metric") + 1], "1")

    def test_managed_route_inventory_is_bounded_and_never_relaxes_authority(self):
        route = {"dev": "pztun0", "dst": "default", "metric": 1, "protocol": "static"}
        self.assertTrue(probe.managed_default([route]))
        for bad in [{"scope": "link"}, {"gateway": "192.0.2.2"}, {"metric": 20001},
                    {"protocol": "boot"}, {"table": "other"}, {"flags": ["linkdown"]}]:
            self.assertFalse(probe.managed_default([{**route, **bad}]))
        self.assertFalse(probe.managed_default([route, route]))
        penalty = probe.summarize_defaults([{**route, "scope": "link", "metric": 20001}])
        self.assertIn("scope=link", penalty)
        self.assertIn("metric=20001", penalty)
        invalid = probe.summarize_defaults([{"gateway": "192.0.2.2", "scope": "secret",
                                             "table": "secret", "protocol": "secret",
                                             "metric": "secret", "type": "secret"}])
        self.assertNotIn("192.0.2.2", invalid)
        self.assertNotIn("secret", invalid)

    def test_rejects_replaced_persistent_or_unrelated_links(self):
        live = {"ifindex": 9, "ifname": "pztun0", "mtu": 1500,
                "linkinfo": {"info_kind": "tun", "info_data": {"type": "tun", "persist": False}}}
        self.assertTrue(probe.owns_nonpersistent_link(live, 9))
        for bad in [{"ifindex": 8}, {"ifname": "unrelated"},
                    {"linkinfo": {"info_kind": "tun", "info_data": {"type": "tun", "persist": True}}},
                    {"linkinfo": {"info_kind": "tun", "info_data": {"type": "tun"}}}]:
            self.assertFalse(probe.owns_nonpersistent_link({**live, **bad}, 9))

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
