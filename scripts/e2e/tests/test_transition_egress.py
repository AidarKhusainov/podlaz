import errno
import socket
import unittest
from unittest.mock import Mock, call, patch

from scripts.e2e.lib.transition_egress import exercise_uplink, sample_transition


class TransitionEgressTests(unittest.TestCase):
    @patch("scripts.e2e.lib.transition_egress.socket.socket")
    def test_exercises_every_path_even_when_kernel_rejects(self, create):
        probe = create.return_value.__enter__.return_value
        probe.sendto.side_effect = PermissionError(errno.EPERM, "rejected")
        probe.connect.side_effect = PermissionError(errno.EPERM, "rejected")
        exercise_uplink("host0", "192.0.2.9")
        self.assertEqual(probe.setsockopt.call_args_list, [
            call(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"host0\0")
        ] * 3)
        self.assertEqual(probe.sendto.call_args.args[1], ("192.0.2.9", 53))
        self.assertEqual(probe.connect.call_args_list, [call(("192.0.2.9", 53)), call(("192.0.2.9", 443))])
        probe.setsockopt.side_effect = PermissionError(errno.EPERM, "cannot bind")
        with self.assertRaises(PermissionError):
            exercise_uplink("host0", "192.0.2.9")

    def test_requires_full_sample_while_command_is_running_and_preserves_return_code(self):
        command = Mock()
        probe = Mock()
        for code in (0, 3):
            command.poll.side_effect = [None, None, code]
            command.returncode = code
            self.assertEqual(sample_transition(command, probe), code)
            probe.assert_called_once_with()
            probe.reset_mock()
            command.poll.side_effect = [None, code]
            with self.assertRaises(RuntimeError):
                sample_transition(command, probe)
            probe.reset_mock()
