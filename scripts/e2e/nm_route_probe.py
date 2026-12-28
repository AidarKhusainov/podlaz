"""One disposable nspawn guest only. No desktop or daemon configuration changes."""
import ipaddress
import json
import os
from pathlib import Path
import re
import socket
import subprocess as sp
import sys
import tempfile
import time
from urllib.parse import urlsplit
from uuid import UUID

TUN = "pztun0"
UPLINK = "host0"
MARK = 20570
TABLE = "51820"
GUARD = "pz_route_research"
RULE = ["pref", "101", "not", "fwmark", str(MARK), "lookup", TABLE]
XRAY = "/usr/lib/podlaz/xray"
STAGE = "preflight"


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
    run("resolvectl", "flush-caches")
    address = run("getent", "ahostsv4", "example.com").split()[0]
    ipaddress.IPv4Address(address)
    stage("https")
    routes = json.loads(run("ip", "-4", "-j", "route", "get", address))
    require(len(routes) == 1 and routes[0]["dev"] == link)
    tx = Path("/sys/class/net", link, "statistics/tx_packets")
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
            table = "main" if mode == "main" else TABLE
            stage("routing")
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
                defaults = json.loads(run("ip", "-4", "-j", "route", "show", "table", "all", "default", "dev", TUN))
                require(len(defaults) == 1 and matches_default(defaults[0], table))
                for options, want in [((), TUN), (("oif", UPLINK, "mark", str(MARK)), UPLINK)]:
                    result = json.loads(run("ip", "-4", "-j", "route", "get", uri.hostname, *options))
                    require(len(result) == 1 and result[0]["dev"] == want)
                before = count("transport")
                address = traffic(TUN)
                require(count("transport") > before)
                stage("deny-physical")
                verify_denial(address)
                if phase == "before":
                    verdict = observe(TUN, child)
            require(child.poll() is None and socket.if_nametoindex(TUN) == identity)
            stage("loss")
            child.kill()
            child.wait(timeout=10)
            require(not Path("/sys/class/net", TUN).exists())
            verify_denial(address)
            if table == TABLE:
                require(run("ip", "-4", "-j", "rule") == owned_rules)
                run("ip", "-4", "rule", "del", *RULE)
        finally:
            if child.poll() is None:
                child.kill()
                child.wait(timeout=10)
    # A failed check leaves protection armed until the guest is destroyed.
    stage("release")
    require(signature(guard()) == owned)
    run("nft", "delete", "table", "inet", GUARD)
    require(direct(address) == 0)
    wait_uplink()
    return verdict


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
    if mode == "uplink":
        wait_uplink()
    elif mode == "shipped":
        observe("podlaz0")
        require(direct(traffic("podlaz0")) != 0)
    else:
        require(mode in ("policy", "main"))
        wait_uplink()
        verdict = candidate(mode)
        print("candidate-result=" + verdict, flush=True)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        # Never publish command arguments, provider settings, responses or logs.
        print("probe-failure=" + STAGE + "." + type(exc).__name__, flush=True)
        if isinstance(exc, sp.CalledProcessError):
            print("command=" + Path(exc.cmd[0]).name + " status=" + str(exc.returncode), flush=True)
        sys.exit(1)
