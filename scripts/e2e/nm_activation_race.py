"""Disposable guest only. Lose the external TUN after validation, before activation."""
import json
from pathlib import Path
import re
import subprocess
import time

import nm_route_probe as probe


ROOT = "/org/freedesktop/NetworkManager"
PROPERTIES = "org.freedesktop.DBus.Properties"
LINK = Path("/sys/class/net", probe.TUN)


def recreated(links, identity):
    if len(links) != 1:
        return False
    link = links[0]
    index = link.get("ifindex")
    info = link.get("linkinfo", {})
    data = info.get("info_data", {})
    return (link.get("ifname") == probe.TUN and type(index) is int and index > 0
            and index != identity and info.get("info_kind") == "tun"
            and data.get("type") == "tun" and data.get("persist") is True)


def device_state(owner, device):
    if device not in probe.bus_reply(owner, ROOT, probe.NM, "GetAllDevices"):
        return "removed"
    properties = probe.bus_reply(owner, device, PROPERTIES, "GetAll", "s", probe.NM + ".Device")
    probe.require(properties["Interface"]["data"] == probe.TUN)
    real = properties["Real"]["data"]
    probe.require(type(real) is bool)
    return "real" if real else "placeholder"


def real_device(owner):
    path = probe.bus_reply(owner, ROOT, probe.NM, "GetDeviceByIpIface", "s", probe.TUN)
    probe.require(re.fullmatch(ROOT + r"/Devices/\d+", path))
    probe.require(device_state(owner, path) == "real")
    return path


def activate_stale(owner, profile, device, state, uid):
    # Use the original D-Bus service owner and both original object paths.
    # The unique bus owner prevents accidentally talking to a restarted NM.
    try:
        active = probe.bus_reply(owner, ROOT, probe.NM, "ActivateConnection", "ooo",
                                 profile, device, "/")
    except subprocess.CalledProcessError as error:
        # A dropped object is different from an unrealized placeholder.
        # Only in the former case compare the separate name-based control.
        probe.require(state == "removed" and "Device not found" in error.stderr)
        print("race-stale-path=rejected", flush=True)
        probe.require(not LINK.exists() and probe.detached(uid) and probe.manager_owner() == owner)
        probe.run("nmcli", "-w", "25", "connection", "up", "uuid", uid, "ifname", probe.TUN)
        replacement = real_device(owner)
        properties = probe.bus_reply(owner, replacement, PROPERTIES, "GetAll", "s", probe.NM + ".Device")
        active = properties["ActiveConnection"]["data"]
        print("race-name-control=accepted", flush=True)
    else:
        print("race-stale-path=accepted", flush=True)
    probe.require(re.fullmatch(ROOT + r"/ActiveConnection/\d+", active))
    return active


def exercise(child, identity, nameservers, owned, address):
    probe.stage("race-prepare")
    probe.require(probe.run("systemd-detect-virt", "--container").strip() == "systemd-nspawn")
    probe.require(probe.signature(probe.guard()) == owned)
    uid = probe.prepare_l3(child, identity, nameservers)
    expected = probe.memory_profile(uid)
    owner, profile, _ = expected
    device = real_device(owner)
    probe.stage("race-final-precheck")
    probe.require(probe.manager_owner() == owner)
    probe.verify_child_link(child, identity)
    child.kill()
    child.wait(timeout=10)
    probe.stage("race-witness-absence")
    deadline = time.monotonic() + 10
    while True:
        state = device_state(owner, device)
        if not LINK.exists() and state != "real" and probe.detached(uid):
            break
        probe.require(time.monotonic() < deadline)
        time.sleep(0.1)
    print("race-after-loss=" + state, flush=True)
    probe.require(not probe.tun_defaults() and probe.memory_profile(uid) == expected)
    probe.verify_denial(address)
    probe.stage("race-submit-stale-activation")
    probe.require(not LINK.exists() and device_state(owner, device) == state)
    active = activate_stale(owner, profile, device, state, uid)
    probe.stage("race-verify-kernel-identity")
    links = json.loads(probe.run("ip", "-j", "-d", "link", "show", "dev", probe.TUN))
    probe.require(recreated(links, identity))
    print("race-kernel-link=new-persistent-tun", flush=True)
    new_index = links[0]["ifindex"]
    probe.stage("race-verify-active-object")
    replacement = real_device(owner)
    probe.require(state != "placeholder" or replacement == device)
    deadline = time.monotonic() + 25
    while True:
        properties = probe.bus_reply(owner, active, PROPERTIES, "GetAll", "s", probe.NM + ".Connection.Active")
        probe.require(properties["Connection"]["data"] == profile and properties["Uuid"]["data"] == uid
                      and properties["Devices"]["data"] == [replacement])
        if properties["State"]["data"] == 2:
            break
        probe.require(properties["State"]["data"] == 1 and time.monotonic() < deadline)
        time.sleep(0.1)
    probe.require(probe.active_l3(uid))
    print("race-active-without-xray=yes tun-default-count=" + str(len(probe.tun_defaults())), flush=True)
    probe.verify_denial(address)
    probe.stage("race-release-exact-activation")
    probe.require(probe.signature(probe.guard()) == owned and probe.memory_profile(uid) == expected)
    current = json.loads(probe.run("ip", "-j", "-d", "link", "show", "dev", probe.TUN))
    probe.require(recreated(current, identity) and current[0]["ifindex"] == new_index)
    probe.require(probe.active_l3(uid) and real_device(owner) == replacement)
    probe.run("busctl", "--system", "call", owner, ROOT, probe.NM, "DeactivateConnection", "o", active)
    deadline = time.monotonic() + 15
    while not probe.detached(uid):
        probe.require(time.monotonic() < deadline)
        time.sleep(0.1)
    probe.delete_memory_profile(uid, expected)
    while LINK.exists():
        probe.require(time.monotonic() < deadline)
        time.sleep(0.1)
    probe.require(not probe.tun_defaults() and probe.signature(probe.guard()) == owned)
    print("race-release=clean", flush=True)
    return "race-characterized"
