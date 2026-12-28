import unittest
from unittest.mock import patch

import nm_activation_race as race


class ActivationIdentity(unittest.TestCase):
    def test_only_new_persistent_kernel_tun_proves_recreation(self):
        tun = {"type": "tun", "persist": True}
        info = {"info_kind": "tun", "info_data": tun}
        link = {"ifindex": 10, "ifname": "pztun0", "linkinfo": info}
        self.assertTrue(race.recreated([link], 9))
        for change in ({"ifindex": 9}, {"ifindex": 0}, {"ifname": "other"},
                       {"linkinfo": {}}, {"linkinfo": {**info, "info_kind": "dummy"}},
                       {"linkinfo": {**info, "info_data": {"type": "tun"}}},
                       {"linkinfo": {**info, "info_data": {**tun, "persist": False}}},
                       {"linkinfo": {**info, "info_data": {**tun, "type": "tap"}}}):
            self.assertFalse(race.recreated([{**link, **change}], 9))
        self.assertFalse(race.recreated([link, link], 9))
        self.assertFalse(race.recreated([], 9))

    @patch.object(race.probe, "bus_reply")
    def test_old_path_with_real_false_is_a_placeholder_not_a_live_link(self, call):
        old = "/org/freedesktop/NetworkManager/Devices/9"
        call.side_effect = [[old], {"Real": {"data": False}, "Interface": {"data": "pztun0"}}]
        self.assertEqual(race.device_state(":1.23", old), "placeholder")
        call.side_effect = [["/org/freedesktop/NetworkManager/Devices/12"]]
        self.assertEqual(race.device_state(":1.23", old), "removed")
        call.side_effect = [[old], {"Real": {"data": True}, "Interface": {"data": "foreign"}}]
        with self.assertRaises(race.probe.ProbeError):
            race.device_state(":1.23", old)
