"""Attempt ordinary direct traffic while the unprivileged guest CLI is switching."""

import errno
import socket
import subprocess
import sys
import time


# A question for transition.invalid. All packets target a dedicated fixture
# address. The outer veth counters, not a local send result, detect egress.
QUESTION = b"\x00\x01\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x0atransition\x07invalid\x00\x00\x01\x00\x01"


def exercise_uplink(interface, address):
    for kind, port in ((socket.SOCK_DGRAM, 53), (socket.SOCK_STREAM, 53), (socket.SOCK_STREAM, 443)):
        with socket.socket(socket.AF_INET, kind) as probe:
            probe.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, interface.encode() + b"\0")
            probe.setblocking(False)
            try:
                if kind == socket.SOCK_DGRAM:
                    probe.sendto(QUESTION, (address, port))
                else:
                    probe.connect((address, port))
            except OSError as exc:
                if exc.errno not in (errno.EINPROGRESS, errno.EPERM, errno.EACCES, errno.ENETUNREACH, errno.EHOSTUNREACH):
                    raise


def sample_transition(command, sample):
    sampled = False
    while command.poll() is None:
        sample()
        if command.poll() is not None:
            break
        sampled = True
        time.sleep(0.02)
    if not sampled:
        raise RuntimeError("no complete probe while the CLI was running")
    return command.returncode


if __name__ == "__main__":
    interface, address, mode, *selector = sys.argv[1:]
    try:
        if mode == "control":
            exercise_uplink(interface, address)
        elif mode == "connect":
            with subprocess.Popen(["/usr/bin/podlaz", "connect", *selector]) as command:
                raise SystemExit(sample_transition(command, lambda: exercise_uplink(interface, address)))
        else:
            raise RuntimeError("unsupported operation")
    except (RuntimeError, OSError):
        # Distinguish probe setup/sampling errors from an expected CLI failure.
        raise SystemExit(125) from None
