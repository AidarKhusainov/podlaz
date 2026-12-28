"""One disposable nspawn guest only. No desktop or daemon configuration changes."""
import ipaddress
import json
import os
from pathlib import Path
import re
import signal
import socket
import struct
import subprocess as sp
import sys
import tempfile
import time
from urllib.parse import urlsplit
from uuid import UUID, uuid4

TUN = "pztun0"
UPLINK = "host0"
MARK = 20570
TABLE = "51820"
GUARD = "pz_route_research"
RULE = ["pref", "101", "not", "fwmark", str(MARK), "lookup", TABLE]
XRAY = "/usr/lib/podlaz/xray"
STAGE = "preflight"
NM = "org.freedesktop.NetworkManager"
SETTINGS = "/org/freedesktop/NetworkManager/Settings"
CONNECTION = NM + ".Settings.Connection"


class ProbeError(Exception):
    pass


def require(condition):
    if not condition:
        raise ProbeError


def stage(name):
    global STAGE
    STAGE = name
    print(f"probe-step={name}", flush=True)


def run(*args, stdin=None):
    return sp.run(args, text=True, capture_output=True, timeout=30, check=True, input=stdin).stdout


def online(device=None):
    if device:
        state = run("nmcli", "-g", "GENERAL.IP4-CONNECTIVITY", "device", "show", device)
    else:
        state = run("nmcli", "-t", "-f", "CONNECTIVITY", "general")
    value = state.strip().split()[0]
    if value in ("0", "1", "2", "3", "4"):
        return int(value)
    return ["unknown", "none", "portal", "limited", "full"].index(value)


def wait_uplink():
    # Allow the distribution's 300s interval plus its request timeout. NM also
    # restores the uplink's route metric after physical connectivity returns.
    deadline = time.monotonic() + 330
    while time.monotonic() < deadline:
        if online() == 4 and online(UPLINK) == 4:
            routes = json.loads(run("ip", "-4", "-j", "route", "show", "default"))
            if len(routes) == 1 and routes[0].get("dev") == UPLINK and routes[0].get("metric") == 100:
                return
        time.sleep(2)
    raise ProbeError


def classify(samples):
    require(len(samples) >= 4 and len(set(samples[-4:])) == 1)
    verdicts = {(4, 4, 3): "tun-full", (3, 4, 3): "global-limited", (3, 3, 3): "both-limited"}
    require(samples[-1] in verdicts)
    return verdicts[samples[-1]]


def matches_default(route, table):
    return (route.get("dst") == "default" and route.get("dev") == TUN
            and route.get("type", "unicast") == "unicast" and route.get("scope", "global") == "global"
            and route.get("metric") == 1 and str(route.get("table", "main")) == table)


def tun_defaults():
    # iproute2 suppresses the "dev" field when the kernel dump already
    # filters by oif. Read all routes to verify the complete tuple ourselves.
    routes = json.loads(run("ip", "-4", "-j", "route", "show", "table", "all"))
    return [r for r in routes if r.get("dst") == "default" and r.get("dev") == TUN]


def has_tun_default(table):
    defaults = tun_defaults()
    return len(defaults) == 1 and matches_default(defaults[0], table)


def managed_default(defaults):
    return (len(defaults) == 1 and matches_default(defaults[0], "main")
            and defaults[0].get("protocol") == "static" and not defaults[0].get("flags")
            and not any(key in defaults[0] for key in ("gateway", "via", "nexthops", "nhid")))


def summarize_defaults(defaults):
    # Never print raw netlink data, addresses, names or profile identifiers.
    result = f"tun-default-count={len(defaults)}"
    if len(defaults) != 1:
        return result
    route = defaults[0]
    for key, default, allowed in (
        ("table", "main", ("main",)), ("type", "unicast", ("unicast",)),
        ("scope", "global", ("global", "link", "host")),
        ("protocol", "boot", ("static", "boot", "kernel", "dhcp")),
    ):
        value = route.get(key, default)
        result += f" {key}={value if value in allowed else 'other'}"
    metric = route.get("metric")
    result += f" metric={metric if type(metric) is int and 0 <= metric < 2**32 else 'unknown'}"
    return result + f" gateway={'gateway' in route} flags={bool(route.get('flags'))}"


def check_managed_default(child, identity, uid, phase):
    # NM adds 20000 to a default metric until its own connectivity check
    # succeeds. Keep the pre-use bound and never accept a penalized route.
    deadline = time.monotonic() + 30
    previous = None
    while True:
        require(active_l3(uid))
        verify_child_link(child, identity)
        defaults = tun_defaults()
        summary = summarize_defaults(defaults)
        if summary != previous:
            print(summary + f" tun-connectivity={online(TUN)}", flush=True)
            previous = summary
        if managed_default(defaults):
            return
        require(phase == "before" and time.monotonic() < deadline)
        time.sleep(0.5)


def scoped_dns(link):
    answer = run("resolvectl", "--cache=no", "--interface=" + link, "-4", "query", "example.com")
    for line in answer.splitlines():
        ips, sep, device = line.partition(" -- link: ")
        if sep and device.split()[:1] == [link]:
            for token in ips.split():
                try:
                    ipaddress.IPv4Address(token)
                    return
                except ValueError:
                    pass
    raise ProbeError


def direct(address):
    return sp.run(["curl", "--max-time", "6", "--noproxy", "*", "--interface", UPLINK,
                   "--resolve", "example.com:443:" + address, "-4fsS", "-o", "/dev/null",
                   "https://example.com/"], capture_output=True, timeout=10).returncode


def traffic(link):
    stage("dns")
    scoped_dns(link)
    stage("system-dns")
    run("resolvectl", "flush-caches")
    address = run("getent", "ahostsv4", "example.com").split()[0]
    ipaddress.IPv4Address(address)
    stage("https-route")
    routes = json.loads(run("ip", "-4", "-j", "route", "get", address))
    require(len(routes) == 1 and routes[0]["dev"] == link)
    tx = Path("/sys/class/net", link, "statistics/tx_packets")
    stage("https")
    before = int(tx.read_text())
    run("curl", "--max-time", "20", "--noproxy", "*", "-4fsS", "-o", "/dev/null", "https://example.com/")
    require(int(tx.read_text()) > before)
    return address


def observe(link, child=None):
    identity = socket.if_nametoindex(link)
    started = time.monotonic()
    samples = []
    stage("natural-check")
    while True:
        require(child is None or child.poll() is None)
        require(socket.if_nametoindex(link) == identity)
        reading = (online(), online(link), online(UPLINK))
        if not samples or samples[-1] != reading:
            print("nm={} global={} tun={} uplink={}".format(int(time.monotonic() - started), *reading), flush=True)
        samples.append(reading)
        if time.monotonic() - started >= 330:
            break
        time.sleep(5)
    verdict = classify(samples)
    print("natural-result=" + verdict, flush=True)
    require(socket.if_nametoindex(link) == identity)
    return verdict


def signature(body):
    if isinstance(body, list):
        return [signature(item) for item in body]
    if isinstance(body, dict):
        return {key: signature(value) for key, value in body.items() if key not in ("packets", "bytes")}
    return body


def guard():
    return json.loads(run("nft", "-a", "-j", "list", "table", "inet", GUARD))


def count(label):
    values = [expr["counter"]["packets"] for entry in guard()["nftables"]
              if entry.get("rule", {}).get("comment") == label
              for expr in entry["rule"]["expr"] if "counter" in expr]
    require(len(values) == 1)
    return values[0]


def verify_denial(address):
    before = count("blocked")
    require(direct(address) != 0 and count("blocked") > before)


def owns_active_l3(rows, uid):
    selected = [line for line in rows.splitlines()
                if line.startswith(uid + ":") or line.endswith(":" + TUN)]
    return selected == [f"{uid}:probe-l3:tun:{TUN}"]


def owns_nonpersistent_link(link, identity):
    info = link.get("linkinfo", {})
    data = info.get("info_data", {})
    return (link.get("ifname") == TUN and link.get("ifindex") == identity
            and link.get("mtu") == 1500 and info.get("info_kind") == "tun"
            and data.get("type") == "tun" and data.get("persist") is False)


def verify_child_link(child, identity):
    links = json.loads(run("ip", "-j", "-d", "link", "show", "dev", TUN))
    require(len(links) == 1 and owns_nonpersistent_link(links[0], identity))
    require(child.poll() is None)


def active_l3(uid):
    return owns_active_l3(run("nmcli", "-t", "-f", "UUID,NAME,TYPE,DEVICE",
                              "connection", "show", "--active"), uid)


def l3_profiles():
    return run("nmcli", "-t", "-f", "UUID,NAME,TYPE", "connection", "show").splitlines()


def bus_reply(*args):
    value, = json.loads(run("busctl", "--system", "--json=short", "call", *args))["data"]
    return value


def manager_owner():
    owner = bus_reply("org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus",
                      "GetNameOwner", "s", NM)
    require(re.fullmatch(r":\d+\.\d+", owner))
    return owner


def memory_profile(uid):
    owner = manager_owner()
    path = bus_reply(owner, SETTINGS, NM + ".Settings", "GetConnectionByUuid", "s", uid)
    require(re.fullmatch(SETTINGS + r"/\d+", path))
    properties = bus_reply(owner, path, "org.freedesktop.DBus.Properties", "GetAll", "s", CONNECTION)
    # NM's keyfile plugin backs in-memory profiles with /run files.
    # Never accept a saved profile or an unrelated/shadowing filename.
    filename = properties["Filename"]["data"]
    prefix = "/run/NetworkManager/system-connections/probe-l3"
    require(properties["Unsaved"]["data"] is True and
            filename in ("", prefix + ".nmconnection", prefix + "-" + uid + ".nmconnection"))
    settings = bus_reply(owner, path, CONNECTION, "GetSettings")
    connection = settings["connection"]
    for key, value in (("id", "probe-l3"), ("uuid", uid), ("type", "tun"),
                       ("interface-name", TUN), ("autoconnect", False)):
        require(connection[key]["data"] == value)
    # NM updates its last-success timestamp during activation.
    connection.pop("timestamp", None)
    return owner, path, (settings, filename)


def detached(uid):
    rows = run("nmcli", "-t", "-f", "UUID,NAME,TYPE,DEVICE", "connection", "show", "--active")
    return not any(row.startswith(uid + ":") or row.endswith(":" + TUN) for row in rows.splitlines())


def delete_memory_profile(uid, expected):
    require(detached(uid) and memory_profile(uid) == expected)
    owner, path, (_, filename) = expected
    run("busctl", "--system", "call", owner, path, CONNECTION, "Delete")
    require(not any(row.startswith(uid + ":") for row in l3_profiles()))
    require(not filename or not os.path.lexists(filename))


def prepare_l3(child, identity, nameservers):
    # Reverse the order of the persistent-TUN experiment. Start the unmodified
    # Xray first, then let NM alone own L3 on that existing nonpersistent link.
    stage("l3-prepare")
    verify_child_link(child, identity)
    uid = str(uuid4())
    require(not any(row.startswith(uid + ":") or ":probe-l3:" in row for row in l3_profiles()))
    # NetworkManager defaults a route without a gateway to scope link.
    # Request RT_SCOPE_UNIVERSE (0) explicitly, as in the direct main control.
    run("nmcli", "connection", "add", "save", "no", "type", "tun", "ifname", TUN,
        "con-name", "probe-l3", "connection.uuid", uid, "connection.autoconnect", "no",
        "tun.mode", "tun", "tun.pi", "no", "ipv4.method", "manual",
        "ipv4.addresses", "192.0.2.1/30", "ipv4.routes", "0.0.0.0/0 scope=0 table=254",
        "ipv4.route-metric", "1",
        "ipv4.dns", ",".join(nameservers), "ipv4.dns-priority", "-30000",
        "ipv4.dns-search", "~.", "ipv6.method", "disabled")
    require(l3_profiles().count(f"{uid}:probe-l3:tun") == 1)
    return uid


def activate_l3(child, identity, nameservers):
    uid = prepare_l3(child, identity, nameservers)
    stage("l3-activate")
    verify_child_link(child, identity)
    run("nmcli", "-w", "25", "connection", "up", "uuid", uid, "ifname", TUN)
    require(active_l3(uid))
    verify_child_link(child, identity)
    return uid


def relinquish_l3(child, identity, uid):
    stage("l3-release")
    verify_child_link(child, identity)
    require(active_l3(uid))
    run("nmcli", "-w", "25", "connection", "down", "uuid", uid)
    verify_child_link(child, identity)
    require(not active_l3(uid) and l3_profiles().count(f"{uid}:probe-l3:tun") == 1)
    run("nmcli", "connection", "delete", "uuid", uid)
    require(not any(row.startswith(uid + ":") for row in l3_profiles()))
    verify_child_link(child, identity)
    require(not json.loads(run("ip", "-4", "-j", "route", "show", "table", "all", "dev", TUN)))


def verify_loss_events(records, identity):
    # RTMGRP_LINK is subscribed before SIGKILL. A final link dump alone
    # cannot exclude a short-lived replacement between observations.
    deleted = False
    for data in records:
        offset = 0
        while offset < len(data):
            require(len(data) - offset >= 32)  # nlmsghdr + ifinfomsg
            length, kind = struct.unpack_from("=IH", data, offset)
            end = offset + length
            require(32 <= length and end <= len(data) and kind in (16, 17))  # NEWLINK, DELLINK
            index, = struct.unpack_from("=i", data, offset + 20)
            attr = offset + 32
            name = None
            while attr < end:
                require(end - attr >= 4)
                size, key = struct.unpack_from("=HH", data, attr)
                require(size >= 4 and attr + size <= end)
                if key == 3:  # IFLA_IFNAME
                    name = data[attr + 4:attr + size].rstrip(b"\0")
                attr += (size + 3) & ~3
            require(name)
            if name == TUN.encode() or index == identity:
                require(name == TUN.encode() and index == identity and not deleted)
                deleted = kind == 17
            offset += (length + 3) & ~3
    require(deleted)


def loss_events(observer):
    observer.setblocking(False)
    while True:
        try:
            data, _, flags, sender = observer.recvmsg(65536)
        except BlockingIOError:
            return
        require(sender[0] == 0 and not flags & socket.MSG_TRUNC)
        yield data


def lost_l3_clean(identity, uid):
    links = json.loads(run("ip", "-j", "-d", "link", "show"))
    recreated = [link for link in links if link["ifindex"] == identity or link["ifname"] == TUN]
    if recreated:
        persistent = any(link.get("linkinfo", {}).get("info_data", {}).get("persist") is True
                         for link in recreated)
        print(f"loss-link-present=true persistent={persistent}", flush=True)
        raise ProbeError
    routes = []
    for family in ("-4", "-6"):
        routes.extend(json.loads(run("ip", family, "-j", "route", "show", "table", "all")))
    orphan = any(hop.get("dev") in (TUN, f"if{identity}") for route in routes
                 for hop in [route, *route.get("nexthops", [])])
    stale_dns = False
    for query in ("dns", "domain", "default-route"):
        lines = run("resolvectl", query).splitlines()
        require(any(f"({UPLINK}):" in row for row in lines))
        stale_dns |= any(f"({TUN}):" in row or re.match(rf"^Link\s+{identity}\b", row)
                         for row in lines)
    inactive = detached(uid)
    print(f"loss-link-present=false orphan-route={orphan} stale-dns={stale_dns} detached={inactive}", flush=True)
    return not orphan and not stale_dns and inactive


def managed_loss(child, identity, uid, address, owned):
    stage("loss-authority")
    expected = memory_profile(uid)
    with socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, socket.NETLINK_ROUTE) as observer:
        observer.bind((0, 1))  # RTMGRP_LINK
        check_managed_default(child, identity, uid, "loss")
        require(signature(guard()) == owned)
        verify_child_link(child, identity)
        stage("loss-while-active")
        child.kill()
        require(child.wait(timeout=10) == -signal.SIGKILL)
        stage("loss-convergence")
        deadline = time.monotonic() + 10
        while not lost_l3_clean(identity, uid):
            require(time.monotonic() < deadline)
            time.sleep(0.25)
        stage("loss-denial")
        verify_denial(address)
        require(signature(guard()) == owned and lost_l3_clean(identity, uid))
        stage("loss-profile-release")
        delete_memory_profile(uid, expected)
        stage("loss-profile-denial")
        verify_denial(address)
        require(lost_l3_clean(identity, uid))
        stage("loss-link-history")
        verify_loss_events(loss_events(observer), identity)
        print("loss-original-deleted=true recreated=false", flush=True)
    return "managed-loss-clean"


def release_guard(owned, address, verdict):
    # A failed check leaves protection armed until the guest is destroyed.
    stage("release")
    require(signature(guard()) == owned)
    run("nft", "delete", "table", "inet", GUARD)
    stage("physical-control")
    require(direct(address) == 0)
    stage("physical-restoration")
    wait_uplink()
    return verdict


def candidate(mode):
    # The endpoint is deliberately off-link. Main must select TUN for unbound
    # transport; only a socket really bound to the uplink can reach the server.
    stage("transport")
    uri = urlsplit(Path("/run/podlaz-synthetic-xray/client-uri").read_text().strip())
    require(uri.scheme == "vless" and uri.hostname == "172.31.253.1" and uri.port)
    require(not Path("/sys/class/net", TUN).exists())
    require(not any(str(r.get("table")) == TABLE for r in json.loads(run("ip", "-4", "-j", "route", "show", "table", "all"))))
    require(not any(r.get("priority") == 101 or str(r.get("table")) == TABLE
                    for r in json.loads(run("ip", "-4", "-j", "rule"))))
    config = {
        "inbounds": [{"protocol": "tun", "settings": {"name": TUN, "MTU": 1500}}],
        "outbounds": [{"protocol": "vless", "settings": {"vnext": [{
            "address": uri.hostname, "port": uri.port,
            "users": [{"id": str(UUID(uri.username)), "encryption": "none"}]}]},
            "streamSettings": {"network": "tcp", "sockopt": {"interface": UPLINK, "mark": MARK}}}],
    }
    nameservers = run("resolvectl", "dns", UPLINK).split(": ", 1)[1].split()
    require(nameservers and all(ipaddress.IPv4Address(ns) for ns in nameservers))
    managed = mode in ("managed", "managed-loss")
    if mode == "activation-race":
        address = str(ipaddress.IPv4Address(run("getent", "ahostsv4", "example.com").split()[0]))
    stage("arm")
    # create is exclusive. No direct DNS or connectivity-check exception.
    run("nft", "-f", "-", stdin=f"""
create table inet {GUARD}
add chain inet {GUARD} output {{ type filter hook output priority -10; policy drop; }}
add rule inet {GUARD} output oifname "lo" accept
add rule inet {GUARD} output oifname "{TUN}" accept
add rule inet {GUARD} output oifname "{UPLINK}" meta mark {MARK} ip daddr {uri.hostname} tcp dport {uri.port} counter accept comment "transport"
add rule inet {GUARD} output counter drop comment "blocked"
""")
    owned = signature(guard())
    with tempfile.TemporaryDirectory(dir="/run") as tmp:
        path = Path(tmp, "client.json")
        path.write_text(json.dumps(config))
        stage("xray")
        child = sp.Popen([XRAY, "run", "-config", str(path)], stdout=sp.DEVNULL, stderr=sp.DEVNULL)
        try:
            deadline = time.monotonic() + 10
            while not Path("/sys/class/net", TUN).exists():
                require(time.monotonic() < deadline and child.poll() is None)
                time.sleep(0.05)
            identity = socket.if_nametoindex(TUN)
            if mode == "activation-race":
                import nm_activation_race
                verdict = nm_activation_race.exercise(child, identity, nameservers, owned, address)
                require(child.poll() is not None and not Path("/sys/class/net", TUN).exists())
                verify_denial(address)
                return release_guard(owned, address, verdict)
            table = TABLE if mode == "policy" else "main"
            stage("routing")
            if managed:
                uid = activate_l3(child, identity, nameservers)
            else:
                run("ip", "-4", "addr", "add", "192.0.2.1/30", "dev", TUN)
                run("ip", "-4", "route", "add", "default", "dev", TUN, "scope", "global", "metric", "1", "table", table)
                if table == TABLE:
                    run("ip", "-4", "rule", "add", *RULE)
                    owned_rules = run("ip", "-4", "-j", "rule")
                run("resolvectl", "dns", TUN, *nameservers)
                run("resolvectl", "domain", TUN, "~.")
                run("resolvectl", "default-route", TUN, "yes")
            for phase in ("before", "after"):
                stage("verify-" + phase)
                require(child.poll() is None and socket.if_nametoindex(TUN) == identity)
                stage("default-" + phase)
                if managed:
                    check_managed_default(child, identity, uid, phase)
                elif phase == "before":
                    filtered = json.loads(run("ip", "-4", "-j", "route", "show", "table", "all", "default", "dev", TUN))
                    print("filtered-default-count=" + str(len(filtered)) + " device-present="
                          + str(any("dev" in row for row in filtered)), flush=True)
                if not managed:
                    require(has_tun_default(table))
                for options, want in [((), TUN), (("oif", UPLINK, "mark", str(MARK)), UPLINK)]:
                    stage(("bound-underlay-" if options else "unbound-default-") + phase)
                    result = json.loads(run("ip", "-4", "-j", "route", "get", uri.hostname, *options))
                    require(len(result) == 1 and result[0]["dev"] == want)
                stage("transport-count-start")
                before = count("transport")
                address = traffic(TUN)
                stage("transport-count-end")
                require(count("transport") > before)
                stage("deny-physical")
                verify_denial(address)
                if mode == "managed-loss":
                    verdict = managed_loss(child, identity, uid, address, owned)
                    return release_guard(owned, address, verdict)
                if phase == "before":
                    verdict = observe(TUN, child)
            require(child.poll() is None and socket.if_nametoindex(TUN) == identity)
            if mode == "managed":
                relinquish_l3(child, identity, uid)
                verify_denial(address)
            stage("loss")
            child.kill()
            child.wait(timeout=10)
            require(not Path("/sys/class/net", TUN).exists())
            stage("loss-denial")
            verify_denial(address)
            if table == TABLE:
                stage("rule-release")
                require(run("ip", "-4", "-j", "rule") == owned_rules)
                run("ip", "-4", "rule", "del", *RULE)
        finally:
            if child.poll() is None:
                child.kill()
                child.wait(timeout=10)
    return release_guard(owned, address, verdict)


def main():
    os.environ["LC_ALL"] = "C"
    require(run("systemd-detect-virt", "--container").strip() == "systemd-nspawn")
    require(Path("/run/podlaz-synthetic-xray/client-uri").is_file())
    mode, suite = sys.argv[1:]
    require(suite in ("noble", "resolute"))
    require("VERSION_CODENAME=" + suite in Path("/etc/os-release").read_text().splitlines())
    version = run("NetworkManager", "--version").strip()
    require(re.fullmatch(r"1\.\d+\.\d+", version))
    print("nm-version=" + version, flush=True)
    ip_version = re.search(r"iproute2-(\d+\.\d+\.\d+)", run("ip", "-V"))
    if ip_version:
        print("iproute2-version=" + ip_version.group(1), flush=True)
    if mode == "uplink":
        wait_uplink()
    elif mode == "shipped":
        observe("podlaz0")
        require(direct(traffic("podlaz0")) != 0)
    else:
        require(mode in ("policy", "main", "managed", "managed-loss", "activation-race"))
        wait_uplink()
        verdict = candidate(mode)
        print("candidate-result=" + verdict, flush=True)


if __name__ == "__main__":
    sys.modules.setdefault("nm_route_probe", sys.modules[__name__])
    try:
        main()
    except Exception as exc:
        # Never publish command arguments, provider settings, responses or logs.
        print("probe-failure=" + STAGE + "." + type(exc).__name__, flush=True)
        if isinstance(exc, sp.CalledProcessError):
            print("command=" + Path(exc.cmd[0]).name + " status=" + str(exc.returncode), flush=True)
        sys.exit(1)
