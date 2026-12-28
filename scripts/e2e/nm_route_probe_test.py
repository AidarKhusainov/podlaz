import json
import struct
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

    def test_loss_observer_requires_deletion_and_detects_transient_recreation(self):
        def link(kind, index):
            name = b"pztun0\0"
            body = struct.pack("=BBHiIIHH", 0, 0, 0, index, 0, 0, 4 + len(name), 3) + name + b"\0"
            return struct.pack("=IHHII", 16 + len(body), kind, 0, 0, 0) + body

        deleted = link(17, 7)
        probe.verify_loss_events([link(16, 7), deleted], 7)
        for records in [[], [deleted[:-1]], [link(17, 9)], [deleted + link(16, 9)],
                        [deleted, link(16, 7)], [deleted, deleted]]:
            with self.assertRaises(probe.ProbeError):
                probe.verify_loss_events(records, 7)

    @patch.object(probe, "run")
    def test_loss_requires_no_stale_routes_resolver_or_active_connection(self, run):
        baseline = "Link 2 (host0):"
        for stale in ("none", "multipath", "dns", "index", "active", "unknown", "persistent"):
            links = [{"ifindex": 2, "ifname": "host0"}]
            routes = []
            if stale == "persistent":
                links.append({"ifindex": 9, "ifname": "pztun0",
                              "linkinfo": {"info_data": {"persist": True}}})
            if stale == "multipath":
                routes.append({"nexthops": [{"dev": "pztun0"}]})
            dns = {"dns": baseline + "\nLink 8 (pztun0):", "index": baseline + "\nLink 7 (foreign):",
                   "unknown": ""}.get(stale, baseline)
            run.side_effect = [json.dumps(links), json.dumps(routes), "[]", dns, baseline, baseline,
                               "ours:probe-l3:tun:--" if stale == "active" else ""]
            if stale in ("persistent", "unknown"):
                with self.assertRaises(probe.ProbeError):
                    probe.lost_l3_clean(7, "ours")
            else:
                self.assertEqual(probe.lost_l3_clean(7, "ours"), stale == "none")

    @patch.object(probe, "run")
    def test_profile_requires_unsaved_unique_owner_and_exact_uuid(self, run):
        uid = "c745fb00-24d2-48bc-8558-56c06063d1a2"
        path = "/org/freedesktop/NetworkManager/Settings/2"
        attributes = {"id": "probe-l3", "uuid": uid, "type": "tun",
                      "interface-name": "pztun0", "autoconnect": False}
        settings = {"connection": {key: {"data": value} for key, value in attributes.items()}}
        def reply(data):
            return json.dumps({"data": [data]})
        temp = "/run/NetworkManager/system-connections/probe-l3.nmconnection"
        for saved, filename in [(True, ""), (False, "foreign"), (False, temp.replace("/run/", "/etc/")),
                                (False, ""), (False, temp)]:
            run.side_effect = [reply(":1.7"), reply(path), reply({"Unsaved": {"data": not saved},
                               "Filename": {"data": filename}}), reply(settings)]
            if saved or filename not in ("", temp):
                with self.assertRaises(probe.ProbeError):
                    probe.memory_profile(uid)
            else:
                self.assertEqual(probe.memory_profile(uid), (":1.7", path, (settings, filename)))

    @patch.object(probe, "l3_profiles", return_value=[])
    @patch.object(probe, "run")
    @patch.object(probe, "memory_profile")
    def test_refuses_to_delete_active_or_changed_profile(self, memory, run, _):
        expected = (":1.7", "/org/freedesktop/NetworkManager/Settings/2", ({"id": "probe-l3"}, ""))
        for current, active in [(expected, "ours:probe-l3:tun:pztun0"),
                                (expected, "their:other:tun:pztun0"),
                                ((":1.8", *expected[1:]), ""),
                                ((expected[0], "/other", expected[2]), ""),
                                ((*expected[:2], {}), "")]:
            run.reset_mock()
            run.return_value = active
            memory.return_value = current
            with self.assertRaises(probe.ProbeError):
                probe.delete_memory_profile("ours", expected)
            self.assertFalse(any("Delete" in call.args for call in run.call_args_list))
        run.return_value = ""
        memory.return_value = expected
        probe.delete_memory_profile("ours", expected)
        deletes = [call.args for call in run.call_args_list if "Delete" in call.args]
        self.assertEqual(deletes, [("busctl", "--system", "call", *expected[:2],
                                    "org.freedesktop.NetworkManager.Settings.Connection", "Delete")])


if __name__ == "__main__":
    unittest.main()
