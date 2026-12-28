#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=lib/e2e.sh
source "${SCRIPT_DIR}/lib/e2e.sh"

REPORT="${E2E_ARTIFACT_DIR}/hosted-synthetic-tun.txt"
MACHINE="podlaz-synthetic-tun"
HOST_VETH="pzsynt0"
HOST_ENDPOINT_DEV="pzsyntsrv"
GUEST_IF="host0"
NFT_FAMILY="inet"
NFT_TABLE="pzsynt_hosted"
FOREIGN_NFT_TABLE="pzsynt_foreign"
NETWORK_CIDR="172.31.254.0/30"
HOST_CIDR="172.31.254.1/30"
GUEST_CIDR="172.31.254.2/30"
HOST_IP="172.31.254.1"
ENDPOINT_CIDR="172.31.253.1/32"
ENDPOINT_IP="172.31.253.1"
SECOND_ENDPOINT_IP="172.31.253.2"
TRANSITION_PROBE_IP="172.31.253.3"
TRANSITION_PROBE="/workspace/scripts/e2e/lib/transition_egress.py"
GUEST_ROOT="${E2E_TMP_ROOT}/system-guest"
PRIVATE_ROOT="${E2E_TMP_ROOT}/private"
XRAY_ROOT="${PRIVATE_ROOT}/synthetic-xray"
GUEST_CANDIDATE="/opt/podlaz-candidate.deb"
GUEST_XDG="/home/e2e/.local/share/podlaz-hosted-synthetic-tun"
TUN_RULE="/etc/polkit-1/rules.d/49-podlaz-hosted-synthetic-tun.rules"
GUEST_PRIVATE="/tmp/podlaz-hosted-synthetic-tun"
GUEST_MANIFEST="${GUEST_PRIVATE}/network-manifest.json"
HOSTED_NETWORK_AUTHORITY_HELPER="/workspace/scripts/e2e/hosted_synthetic_network_authority.py"
ACTIVE_AUTHORITY_HELPER="/workspace/scripts/e2e/hosted_synthetic_active_authority.py"
HOSTED_CONTROL_DIR="${PODLAZ_E2E_HOSTED_CONTROL_DIR:-}"
HOSTED_CONTROL_TIMEOUT_SECONDS="${PODLAZ_E2E_HOSTED_CONTROL_TIMEOUT_SECONDS:-180}"
HOSTED_CONTROL_PHASES="${PODLAZ_E2E_HOSTED_CONTROL_PHASES:-verified-active terminal-clean}"
HOSTED_EXPECT_CONNECT_FAILURE="${PODLAZ_E2E_HOSTED_EXPECT_CONNECT_FAILURE:-false}"
PODLAZ_E2E_SYNTHETIC_PROTOCOL="${PODLAZ_E2E_SYNTHETIC_PROTOCOL:-vless}"
PODLAZ_E2E_PROFILE_TRANSITIONS="${PODLAZ_E2E_PROFILE_TRANSITIONS:-false}"
PODLAZ_E2E_GUEST_SUITE="${PODLAZ_E2E_GUEST_SUITE:-noble}"
HOSTED_EXPECT_EXTERNAL_TERMINAL="${PODLAZ_E2E_HOSTED_EXPECT_EXTERNAL_TERMINAL:-false}"
HOSTED_OFFLINE_DISCONNECT="${PODLAZ_E2E_HOSTED_OFFLINE_DISCONNECT:-false}"

EVIDENCE_KEYS=(
  candidate.provenance
  ordinary_user.boundary
  proxy_only.connect
  proxy_only.data_plane
  proxy_only.clean_disconnect
  tun.verified_active
  tun.system_dns
  tun.https_tls
  tun.doctor
  tun.clean_disconnect
  tun.terminal_cleanup
  tun.recovery_clean
  guest.baseline_restored
  outer.cleanup
  artifact.privacy
)

if [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]]; then
  EVIDENCE_KEYS+=(
    transition.second_profile
    transition.repeated_connect
    transition.concurrent_connects
    transition.a_to_b
    transition.b_to_a
    transition.failed_switch_restored
    transition.distinct_failure_restored
    transition.direct_egress_blocked
    transition.resolver_restarted
    transition.scoped_dns_rollback
    transition.fresh_failure_reconnected
    transition.lost_response_committed
    transition.restart_restored
    transition.selection_preserved
  )
fi

if [[ "${PODLAZ_E2E_GUEST_SUITE}" == resolute ]]; then
  EVIDENCE_KEYS+=(
    resolved.systemd259
    resolved.default_route_field
    resolved.active_status
    resolved.active_recovery
    resolved.inactive_status
    resolved.reconnect
  )
fi

if [[ "${HOSTED_EXPECT_EXTERNAL_TERMINAL}" == true ]]; then
  EVIDENCE_KEYS=(
    candidate.provenance
    ordinary_user.boundary
    proxy_only.connect
    proxy_only.data_plane
    proxy_only.clean_disconnect
    tun.verified_active
    tun.terminal_cleanup
    tun.recovery_clean
    guest.baseline_restored
    outer.cleanup
    artifact.privacy
  )
fi

if [[ "${HOSTED_OFFLINE_DISCONNECT}" == true ]]; then
  EVIDENCE_KEYS+=(
    disconnect.probe_target_unreachable
    disconnect.no_default_route
    disconnect.restart_and_repeat
    disconnect.reconnect_after_uplink_restore
  )
fi

CANDIDATE_DEB=""
EXPECTED_COMMIT="${PODLAZ_E2E_CANDIDATE_COMMIT:-${GITHUB_SHA:-}}"
OUTER_DEFAULT_ROUTE=""
OUTER_RULES=""
OUTER_RESOLV_HASH=""
OUTER_IP_FORWARD=""
OUTER_EGRESS_IF=""
NSPAWN_PID=""
XRAY_PID=""
XRAY_PROBE_PID=""
XRAY_HTTP_PID=""
TRANSITION_PROXY_PID=""
SYSTEM_GUEST_ACTIVE=false
TEARDOWN_RUNNING=false
FAILURE_CLASS=none
FAILURE_STEP=none

evidence_recorded() {
  local key="$1"
  [[ -f "${REPORT}" ]] && grep -Eq "^${key}=" "${REPORT}"
}

record_evidence() {
  local key="$1" state="$2"
  [[ "${key}" =~ ^[a-z0-9_.-]+$ ]] || fail "invalid evidence key"
  case "${state}" in
    pass|fail|observed|unavailable) ;;
    *) fail "invalid evidence state for ${key}" ;;
  esac
  ! evidence_recorded "${key}" || fail "duplicate evidence key: ${key}"
  printf '%s=%s\n' "${key}" "${state}" >>"${REPORT}"
}

record_if_missing() {
  local key="$1" state="$2"
  evidence_recorded "${key}" || record_evidence "${key}" "${state}"
}

mark_failure() {
  local class="$1" step="$2"
  case "${class}" in
    product|fixture|infrastructure|capability|diagnostic_unknown) ;;
    *) class=infrastructure ;;
  esac
  FAILURE_CLASS="${class}"
  FAILURE_STEP="${step//[^A-Za-z0-9_.-]/_}"
}

hosted_control_phase_enabled() {
  local phase="$1" configured
  [[ "${phase}" =~ ^[a-z0-9-]+$ ]] || fail "invalid hosted control phase"
  for configured in ${HOSTED_CONTROL_PHASES}; do
    [[ "${configured}" =~ ^[a-z0-9-]+$ ]] || fail "invalid configured hosted control phase"
    [[ "${configured}" == "${phase}" ]] && return 0
  done
  return 1
}

hosted_control_pause() {
  local phase="$1" ready continue attempts
  [[ -n "${HOSTED_CONTROL_DIR}" ]] || return 0
  hosted_control_phase_enabled "${phase}" || return 0
  [[ "${HOSTED_CONTROL_TIMEOUT_SECONDS}" =~ ^[1-9][0-9]*$ ]] || fail "invalid hosted control timeout"
  case "${HOSTED_CONTROL_DIR}" in
    "${E2E_TMP_ROOT}"/*) ;;
    *) fail "hosted control directory must stay inside E2E_TMP_ROOT" ;;
  esac
  install -d -m 0700 "${HOSTED_CONTROL_DIR}"
  ready="${HOSTED_CONTROL_DIR}/${phase}.ready"
  continue="${HOSTED_CONTROL_DIR}/${phase}.continue"
  rm -f -- "${ready}" "${continue}"
  printf 'ready\n' >"${ready}"
  chmod 0600 "${ready}"
  attempts=$((HOSTED_CONTROL_TIMEOUT_SECONDS * 10))
  for _ in $(seq 1 "${attempts}"); do
    if [[ -f "${continue}" && ! -L "${continue}" ]]; then
      rm -f -- "${ready}" "${continue}"
      return 0
    fi
    sleep 0.1
  done
  mark_failure infrastructure "hosted.control.${phase}"
  return 1
}

finalize_report() {
  local key
  for key in "${EVIDENCE_KEYS[@]}"; do
    record_if_missing "${key}" fail
  done
  printf 'failure.class=%s\n' "${FAILURE_CLASS}" >>"${REPORT}"
  printf 'failure.step=%s\n' "${FAILURE_STEP}" >>"${REPORT}"
}

validate_report() {
  python3 - "${REPORT}" "${EVIDENCE_KEYS[@]}" <<'PY'
import re
import sys
from pathlib import Path

path = Path(sys.argv[1])
expected = sys.argv[2:]
if not path.is_file() or path.is_symlink():
    raise SystemExit("hosted synthetic TUN report is missing or invalid")
lines = path.read_text(encoding="utf-8").splitlines()
values = {}
meta = {}
for line in lines:
    m = re.fullmatch(r"([a-z0-9_.-]+)=(pass|fail|observed|unavailable)", line)
    if m:
        key, value = m.groups()
        if key in values:
            raise SystemExit(f"duplicate evidence key: {key}")
        values[key] = value
        continue
    m = re.fullmatch(r"failure\.(class|step)=([A-Za-z0-9_.-]+)", line)
    if m:
        key, value = m.groups()
        if key in meta:
            raise SystemExit(f"duplicate failure metadata: {key}")
        meta[key] = value
        continue
    raise SystemExit("report contains non-normalized data")
if set(values) != set(expected):
    raise SystemExit(f"evidence schema mismatch: expected={sorted(expected)} got={sorted(values)}")
if set(meta) != {"class", "step"}:
    raise SystemExit("failure metadata is incomplete")
if meta["class"] not in {"none", "product", "fixture", "infrastructure", "capability", "diagnostic_unknown"}:
    raise SystemExit("invalid failure class")
for key in expected:
    allowed = {"pass", "observed"} if key == "tun.doctor" else {"pass"}
    if values[key] not in allowed:
        raise SystemExit(f"required evidence is not successful: {key}={values[key]}")
if meta != {"class": "none", "step": "none"}:
    raise SystemExit("successful evidence report contains failure metadata")
PY
}

assert_public_artifact_privacy() {
  local extra
  extra="$(find "${E2E_ARTIFACT_DIR}" -mindepth 1 -maxdepth 1 ! -name 'hosted-synthetic-tun.txt' -print -quit)"
  [[ -z "${extra}" ]] || return 1
  [[ -f "${REPORT}" && ! -L "${REPORT}" ]] || return 1
  ! grep -Eq 'vless://|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|172[.]31[.](253|254)[.]' "${REPORT}"
}

validate_candidate() {
  local path="$1" arch
  [[ -f "${path}" && ! -L "${path}" ]] || fail "candidate package must be a regular non-symlink file"
  [[ "$(dpkg-deb --field "${path}" Package)" == podlaz ]] || fail "candidate package is not podlaz"
  arch="$(dpkg-deb --field "${path}" Architecture)"
  [[ "${arch}" == "$(dpkg --print-architecture)" ]] || fail "candidate package architecture does not match runner"
  CANDIDATE_DEB="$(readlink -f -- "${path}")"
}

assert_synthetic_range_available() {
  local target="$1"
  python3 - "${target}" <(ip -j -4 addr show) <(ip -j -4 route show table all) <<'PY'
import ipaddress
import json
import sys

target = ipaddress.ip_network(sys.argv[1], strict=False)
with open(sys.argv[2], encoding="utf-8") as f:
    addresses = json.load(f)
for link in addresses:
    for info in link.get("addr_info", []):
        if info.get("family") != "inet":
            continue
        local, prefix = info.get("local"), info.get("prefixlen")
        if local is None or prefix is None:
            continue
        if ipaddress.ip_network(f"{local}/{prefix}", strict=False).overlaps(target):
            raise SystemExit("synthetic range overlaps an existing address")
with open(sys.argv[3], encoding="utf-8") as f:
    routes = json.load(f)
for route in routes:
    dst = route.get("dst")
    if not dst or dst == "default":
        continue
    try:
        candidate = ipaddress.ip_network(dst, strict=False)
    except ValueError:
        continue
    if candidate.overlaps(target):
        raise SystemExit("synthetic range overlaps an existing route")
PY
}

capture_outer_baseline() {
  install -d -m 0700 "${PRIVATE_ROOT}"
  OUTER_DEFAULT_ROUTE="${PRIVATE_ROOT}/outer-default-route.json"
  OUTER_RULES="${PRIVATE_ROOT}/outer-rules.json"
  OUTER_RESOLV_HASH="${PRIVATE_ROOT}/outer-resolv.sha256"
  OUTER_IP_FORWARD="$(cat /proc/sys/net/ipv4/ip_forward)"
  ip -4 -j route show default | jq -S . >"${OUTER_DEFAULT_ROUTE}"
  ip -4 -j rule show | jq -S . >"${OUTER_RULES}"
  sha256sum /etc/resolv.conf | awk '{print $1}' >"${OUTER_RESOLV_HASH}"
  OUTER_EGRESS_IF="$(ip -4 route show default | awk 'NR == 1 {for (i=1; i<=NF; i++) if ($i == "dev") {print $(i+1); exit}}')"
  [[ -n "${OUTER_EGRESS_IF}" ]] || return 1
  ! ip link show dev "${HOST_VETH}" >/dev/null 2>&1 || return 1
  ! ip link show dev "${HOST_ENDPOINT_DEV}" >/dev/null 2>&1 || return 1
  ! sudo -n nft list table "${NFT_FAMILY}" "${NFT_TABLE}" >/dev/null 2>&1 || return 1
  assert_synthetic_range_available "${NETWORK_CIDR}"
  assert_synthetic_range_available "${ENDPOINT_CIDR}"
  if [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]]; then
    assert_synthetic_range_available "${SECOND_ENDPOINT_IP}/32"
    assert_synthetic_range_available "${TRANSITION_PROBE_IP}/32"
  fi
  timeout 30 curl -4 -fsS --max-time 10 -o /dev/null https://github.com/
}

assert_outer_baseline_restored() {
  local current
  cmp -s "${OUTER_DEFAULT_ROUTE}" <(ip -4 -j route show default | jq -S .) || return 1
  cmp -s "${OUTER_RULES}" <(ip -4 -j rule show | jq -S .) || return 1
  current="$(sha256sum /etc/resolv.conf | awk '{print $1}')"
  [[ "${current}" == "$(cat "${OUTER_RESOLV_HASH}")" ]] || return 1
  [[ "$(cat /proc/sys/net/ipv4/ip_forward)" == "${OUTER_IP_FORWARD}" ]] || return 1
  ! ip link show dev "${HOST_VETH}" >/dev/null 2>&1 || return 1
  ! ip link show dev "${HOST_ENDPOINT_DEV}" >/dev/null 2>&1 || return 1
  ! sudo -n nft list table "${NFT_FAMILY}" "${NFT_TABLE}" >/dev/null 2>&1 || return 1
  ! sudo -n iptables -S DOCKER-USER | grep -F 'podlaz-hosted-synthetic-tun-' >/dev/null || return 1
  timeout 30 curl -4 -fsS --max-time 10 -o /dev/null https://github.com/
}

cleanup_outer_plumbing() {
  set +e
  if [[ -n "${OUTER_EGRESS_IF}" ]]; then
    sudo -n iptables -D DOCKER-USER -i "${OUTER_EGRESS_IF}" -o "${HOST_VETH}" -d "${NETWORK_CIDR}" -m conntrack --ctstate ESTABLISHED,RELATED -m comment --comment podlaz-hosted-synthetic-tun-in -j ACCEPT >/dev/null 2>&1 || true
    sudo -n iptables -D DOCKER-USER -i "${HOST_VETH}" -o "${OUTER_EGRESS_IF}" -s "${NETWORK_CIDR}" -m comment --comment podlaz-hosted-synthetic-tun-out -j ACCEPT >/dev/null 2>&1 || true
  fi
  sudo -n nft delete table "${NFT_FAMILY}" "${NFT_TABLE}" >/dev/null 2>&1 || true
  sudo -n ip link del dev "${HOST_VETH}" >/dev/null 2>&1 || true
  sudo -n ip link del dev "${HOST_ENDPOINT_DEV}" >/dev/null 2>&1 || true
  if [[ -n "${OUTER_IP_FORWARD}" ]]; then
    printf '%s\n' "${OUTER_IP_FORWARD}" | sudo -n tee /proc/sys/net/ipv4/ip_forward >/dev/null || return 1
  fi
  set -e
}

stop_synthetic_xray_endpoint() {
  if [[ -n "${XRAY_HTTP_PID}" ]]; then
    kill "${XRAY_HTTP_PID}" >/dev/null 2>&1 || true
    wait "${XRAY_HTTP_PID}" >/dev/null 2>&1 || true
    XRAY_HTTP_PID=""
  fi
  if [[ -n "${XRAY_PROBE_PID}" ]]; then
    kill "${XRAY_PROBE_PID}" >/dev/null 2>&1 || true
    wait "${XRAY_PROBE_PID}" >/dev/null 2>&1 || true
    XRAY_PROBE_PID=""
  fi
  if [[ -n "${XRAY_PID}" ]]; then
    kill "${XRAY_PID}" >/dev/null 2>&1 || true
    wait "${XRAY_PID}" >/dev/null 2>&1 || true
    XRAY_PID=""
  fi
}

stop_system_guest() {
  if [[ "${SYSTEM_GUEST_ACTIVE}" == true ]]; then
    sudo -n machinectl terminate "${MACHINE}" >/dev/null 2>&1 || true
    for _ in $(seq 1 100); do
      ! machinectl show "${MACHINE}" >/dev/null 2>&1 && break
      sleep 0.1
    done
    SYSTEM_GUEST_ACTIVE=false
  fi
  if [[ -n "${NSPAWN_PID}" ]]; then
    kill "${NSPAWN_PID}" >/dev/null 2>&1 || true
    wait "${NSPAWN_PID}" >/dev/null 2>&1 || true
    NSPAWN_PID=""
  fi
}

teardown_all() {
  local saved=$? cleanup_failed=0
  [[ "${TEARDOWN_RUNNING}" == false ]] || return
  TEARDOWN_RUNNING=true
  trap - EXIT
  set +e
  if [[ -n "${TRANSITION_PROXY_PID}" ]]; then
    kill "${TRANSITION_PROXY_PID}" >/dev/null 2>&1 || true
    wait "${TRANSITION_PROXY_PID}" >/dev/null 2>&1 || true
    TRANSITION_PROXY_PID=""
  fi
  stop_synthetic_xray_endpoint || cleanup_failed=1
  stop_system_guest || cleanup_failed=1
  cleanup_outer_plumbing || cleanup_failed=1
  if [[ -n "${OUTER_DEFAULT_ROUTE}" ]]; then
    assert_outer_baseline_restored || cleanup_failed=1
  fi
  if (( cleanup_failed == 0 )); then
    record_if_missing outer.cleanup pass
  else
    record_if_missing outer.cleanup fail
    mark_failure infrastructure outer.cleanup
  fi
  if assert_public_artifact_privacy; then
    record_if_missing artifact.privacy pass
  else
    record_if_missing artifact.privacy fail
    mark_failure fixture artifact.privacy
  fi
  if (( saved != 0 )) && [[ "${FAILURE_CLASS}" == none ]]; then
    mark_failure infrastructure scenario
  fi
  finalize_report
  validate_report || cleanup_failed=1
  set -e
  if (( saved == 0 && cleanup_failed != 0 )); then saved=1; fi
  exit "${saved}"
}

prepare_system_guest() {
  local policy_rc="${GUEST_ROOT}/usr/sbin/policy-rc.d" nm_tmp sudoers_tmp
  sudo -n rm -rf "${GUEST_ROOT}"
  case "${PODLAZ_E2E_GUEST_SUITE}" in
    noble|resolute) ;;
    *) fail "unsupported synthetic guest suite" ;;
  esac
  sudo -n debootstrap --variant=minbase "${PODLAZ_E2E_GUEST_SUITE}" "${GUEST_ROOT}" http://archive.ubuntu.com/ubuntu >"${PRIVATE_ROOT}/debootstrap.log" 2>&1
  printf '#!/bin/sh\nexit 101\n' | sudo -n tee "${policy_rc}" >/dev/null
  sudo -n chmod 0755 "${policy_rc}"
  sudo -n chroot "${GUEST_ROOT}" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get update >"${PRIVATE_ROOT}/guest-apt.log" 2>&1
  sudo -n chroot "${GUEST_ROOT}" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    systemd systemd-sysv dbus ca-certificates sudo iproute2 nftables curl python3 gawk grep sed procps util-linux iputils-ping \
    network-manager systemd-resolved polkitd git jq openssl >>"${PRIVATE_ROOT}/guest-apt.log" 2>&1
  sudo -n rm -f "${policy_rc}"
  sudo -n chroot "${GUEST_ROOT}" apt-get clean >/dev/null 2>&1

  nm_tmp="$(mktemp "${PRIVATE_ROOT}/uplink.XXXXXX")"
  cat >"${nm_tmp}" <<EOF_NM
[connection]
id=synthetic-uplink
type=ethernet
interface-name=${GUEST_IF}
autoconnect=true

[ipv4]
method=manual
address1=${GUEST_CIDR},${HOST_IP}
dns=1.1.1.1;1.0.0.1;
never-default=false

[ipv6]
method=disabled
EOF_NM
  sudo -n install -D -m 0600 "${nm_tmp}" "${GUEST_ROOT}/etc/NetworkManager/system-connections/synthetic-uplink.nmconnection"
  rm -f "${nm_tmp}"
  sudo -n mkdir -p "${GUEST_ROOT}/etc/NetworkManager/conf.d"
  sudo -n install -D -m 0644 /dev/null "${GUEST_ROOT}/etc/NetworkManager/conf.d/10-globally-managed-devices.conf"
  printf '[main]\ndns=systemd-resolved\n' | sudo -n tee "${GUEST_ROOT}/etc/NetworkManager/conf.d/10-synthetic-dns.conf" >/dev/null
  cat <<EOF_NM_MANAGED | sudo -n tee "${GUEST_ROOT}/etc/NetworkManager/conf.d/20-synthetic-uplink.conf" >/dev/null
[device-synthetic-uplink]
match-device=interface-name:=${GUEST_IF}
managed=1
EOF_NM_MANAGED
  sudo -n rm -f "${GUEST_ROOT}/etc/resolv.conf"
  sudo -n ln -s /run/systemd/resolve/stub-resolv.conf "${GUEST_ROOT}/etc/resolv.conf"

  sudo -n chroot "${GUEST_ROOT}" useradd -m -s /bin/bash e2e
  sudoers_tmp="$(mktemp "${PRIVATE_ROOT}/sudoers.XXXXXX")"
  printf 'e2e ALL=(ALL:ALL) NOPASSWD: ALL\n' >"${sudoers_tmp}"
  sudo -n install -D -m 0440 "${sudoers_tmp}" "${GUEST_ROOT}/etc/sudoers.d/e2e-harness"
  rm -f "${sudoers_tmp}"
  sudo -n mkdir -p "${GUEST_ROOT}/workspace" "${GUEST_ROOT}/opt"
  sudo -n touch "${GUEST_ROOT}${GUEST_CANDIDATE}"
  sudo -n chmod 0644 "${GUEST_ROOT}${GUEST_CANDIDATE}"
  sudo -n systemctl --root="${GUEST_ROOT}" enable NetworkManager.service systemd-resolved.service >/dev/null
}

setup_outer_plumbing() {
  for _ in $(seq 1 100); do
    ip link show dev "${HOST_VETH}" >/dev/null 2>&1 && break
    sleep 0.1
  done
  ip link show dev "${HOST_VETH}" >/dev/null 2>&1 || return 1
  sudo -n ip addr add "${HOST_CIDR}" dev "${HOST_VETH}"
  sudo -n ip link set dev "${HOST_VETH}" up
  sudo -n ip link add dev "${HOST_ENDPOINT_DEV}" type dummy
  sudo -n ip addr add "${ENDPOINT_CIDR}" dev "${HOST_ENDPOINT_DEV}"
  if [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]]; then
    sudo -n ip addr add "${SECOND_ENDPOINT_IP}/32" dev "${HOST_ENDPOINT_DEV}"
    sudo -n ip addr add "${TRANSITION_PROBE_IP}/32" dev "${HOST_ENDPOINT_DEV}"
  fi
  sudo -n ip link set dev "${HOST_ENDPOINT_DEV}" up
  printf '1\n' | sudo -n tee /proc/sys/net/ipv4/ip_forward >/dev/null
  sudo -n iptables -I DOCKER-USER 1 -i "${HOST_VETH}" -o "${OUTER_EGRESS_IF}" -s "${NETWORK_CIDR}" -m comment --comment podlaz-hosted-synthetic-tun-out -j ACCEPT
  sudo -n iptables -I DOCKER-USER 1 -i "${OUTER_EGRESS_IF}" -o "${HOST_VETH}" -d "${NETWORK_CIDR}" -m conntrack --ctstate ESTABLISHED,RELATED -m comment --comment podlaz-hosted-synthetic-tun-in -j ACCEPT
  sudo -n nft add table "${NFT_FAMILY}" "${NFT_TABLE}"
  sudo -n nft "add chain ${NFT_FAMILY} ${NFT_TABLE} postrouting { type nat hook postrouting priority srcnat; policy accept; }"
  sudo -n nft add rule "${NFT_FAMILY}" "${NFT_TABLE}" postrouting ip saddr "${NETWORK_CIDR}" oifname "${OUTER_EGRESS_IF}" masquerade
  if [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]]; then
    # Observe only the guest veth and a dedicated off-link synthetic address.
    # These rules have no verdict and disappear with the outer fixture table.
    sudo -n nft "add chain ${NFT_FAMILY} ${NFT_TABLE} transition { type filter hook prerouting priority raw; policy accept; }"
    local port
    for port in 53 443; do
      sudo -n nft add rule "${NFT_FAMILY}" "${NFT_TABLE}" transition iifname "${HOST_VETH}" ip daddr "${TRANSITION_PROBE_IP}" tcp dport "${port}" counter
    done
    sudo -n nft add rule "${NFT_FAMILY}" "${NFT_TABLE}" transition iifname "${HOST_VETH}" ip daddr "${TRANSITION_PROBE_IP}" udp dport 53 counter
  fi
}

guest_exec() {
  sudo -n systemd-run --machine="${MACHINE}" --expand-environment=no --wait --pipe --collect --quiet -- "$@"
}

start_system_guest() {
  sudo -n systemd-nspawn \
    --quiet --boot \
    --directory="${GUEST_ROOT}" \
    --machine="${MACHINE}" \
    --settings=no --private-network \
    --network-veth-extra="${HOST_VETH}:${GUEST_IF}" \
    --bind-ro="${REPO_ROOT}:/workspace" \
    --bind-ro="${XRAY_ROOT}:/run/podlaz-synthetic-xray" \
    --bind-ro="${CANDIDATE_DEB}:${GUEST_CANDIDATE}" \
    --bind=/dev/net/tun \
    --capability=CAP_NET_ADMIN,CAP_NET_RAW \
    --link-journal=no >"${PRIVATE_ROOT}/nspawn.log" 2>&1 &
  NSPAWN_PID=$!
  SYSTEM_GUEST_ACTIVE=true
  setup_outer_plumbing
  for _ in $(seq 1 200); do
    if machinectl show "${MACHINE}" >/dev/null 2>&1 && guest_exec /bin/true >/dev/null 2>&1; then break; fi
    sleep 0.2
  done
  guest_exec /bin/true >/dev/null
  # Expansion is intentionally evaluated by guest bash.
  # shellcheck disable=SC2016
  guest_exec /bin/bash -lc 'state="$(timeout 30 systemctl is-system-running --wait 2>/dev/null || true)"; [[ "$state" == running || "$state" == degraded ]]'
  guest_exec nmcli connection reload
  guest_exec nmcli connection up synthetic-uplink >/dev/null
  guest_exec nmcli -t -f NAME,DEVICE connection show --active | grep -Fx "synthetic-uplink:${GUEST_IF}" >/dev/null
  guest_exec systemctl is-active --quiet NetworkManager.service
  guest_exec systemctl is-active --quiet systemd-resolved.service
  guest_exec test -c /dev/net/tun
  guest_exec ip tuntap add dev pzsynt-probe mode tun
  guest_exec ip link del dev pzsynt-probe
  guest_exec timeout 20 getent ahostsv4 example.com >/dev/null
  guest_exec timeout 30 curl -4 -fsS -o /dev/null https://example.com/
}

install_candidate_in_guest() {
  guest_exec test -r "${GUEST_CANDIDATE}"
  guest_exec /bin/bash -lc "DEBIAN_FRONTEND=noninteractive apt-get install -y '${GUEST_CANDIDATE}' >/run/podlaz-synthetic-install.log 2>&1"
  guest_exec systemctl daemon-reload
  guest_exec systemctl start podlazd.service
  guest_exec systemctl is-active --quiet podlazd.service
}

assert_guest_package_provenance() {
  [[ -n "${EXPECTED_COMMIT}" ]] || return 1
  guest_exec /bin/bash -lc "cd /workspace && source scripts/e2e/lib/e2e.sh && source scripts/e2e/lib/package_provenance.sh && assert_native_deb_arch '${GUEST_CANDIDATE}' \"\$(dpkg --print-architecture)\" && assert_exact_podlaz_package_runtime_provenance '${GUEST_CANDIDATE}' '${EXPECTED_COMMIT}'"
}

start_synthetic_hysteria2_endpoint() {
  local xray_binary="$1" config="${XRAY_ROOT}/server.json" port auth
  auth="$(openssl rand -hex 24)"
  port="$(python3 - "${ENDPOINT_IP}" <<'PY'
import socket, sys
sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
sock.bind((sys.argv[1], 0))
print(sock.getsockname()[1])
sock.close()
PY
)"
  openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 1 \
    -keyout "${XRAY_ROOT}/ca.key" -out "${XRAY_ROOT}/ca.crt" \
    -subj "/CN=Podlaz Synthetic Qualification CA" \
    -addext "basicConstraints=critical,CA:TRUE" >"${XRAY_ROOT}/ca.log" 2>&1
  openssl req -new -newkey rsa:2048 -nodes -sha256 \
    -keyout "${XRAY_ROOT}/server.key" -out "${XRAY_ROOT}/server.csr" \
    -subj "/CN=hy2.example.com" >"${XRAY_ROOT}/server-csr.log" 2>&1
  printf 'subjectAltName=DNS:hy2.example.com\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth\n' >"${XRAY_ROOT}/server.ext"
  openssl x509 -req -sha256 -in "${XRAY_ROOT}/server.csr" \
    -CA "${XRAY_ROOT}/ca.crt" -CAkey "${XRAY_ROOT}/ca.key" \
    -CAcreateserial -days 1 -out "${XRAY_ROOT}/server.crt" \
    -extfile "${XRAY_ROOT}/server.ext" >"${XRAY_ROOT}/server-cert.log" 2>&1
  # Reference Hysteria2 is a test-only remote endpoint, never a Podlaz runtime
  # helper. Verify an immutable release checksum list before executing its binary.
  local reference_binary="${XRAY_ROOT}/hysteria-linux-amd64" hashes="${XRAY_ROOT}/hysteria-hashes.txt" reference_sha
  curl --fail --location --proto '=https' --tlsv1.2 --silent --show-error \
    --output "${hashes}" \
    "https://github.com/HyNetworks/hysteria/releases/download/app%2Fv2.13.0/hashes.txt"
  printf '%s  %s\n' 'e1d2c80994cf57fcef494ea799eedf80088e11fd7243b5b3b23f1288fe1266b5' "${hashes}" | sha256sum --check --status
  printf 'hysteria-reference-phase=hash-list-verified\n'
  reference_sha="$(awk '
    {
      first=$1; second=$2
      sub(/^\\*/, "", first); sub(/^\\*/, "", second)
      count=split(first, segments, "/"); first_name=segments[count]
      count=split(second, segments, "/"); second_name=segments[count]
      if (second_name == "hysteria-linux-amd64" && length(first) == 64) print tolower(first)
      if (first_name == "hysteria-linux-amd64" && length(second) == 64) print tolower(second)
    }
  ' "${hashes}")"
  [[ "${reference_sha}" =~ ^[0-9a-f]{64}$ ]] || { printf "hysteria-reference-phase=missing-binary-hash\n"; return 1; }
  printf "hysteria-reference-phase=binary-hash-selected\n"
  curl --fail --location --proto '=https' --tlsv1.2 --silent --show-error \
    --output "${reference_binary}" \
    "https://github.com/HyNetworks/hysteria/releases/download/app%2Fv2.13.0/hysteria-linux-amd64"
  printf "hysteria-reference-phase=binary-downloaded\n"
  printf '%s  %s\n' "${reference_sha}" "${reference_binary}" | sha256sum --check --status
  printf 'hysteria-reference-phase=binary-verified\n'
  chmod 0700 "${reference_binary}"
  config="${XRAY_ROOT}/reference-server.yaml"
  cat >"${config}" <<EOF_HYSTERIA
listen: "${ENDPOINT_IP}:${port}"
tls:
  cert: "${XRAY_ROOT}/server.crt"
  key: "${XRAY_ROOT}/server.key"
auth:
  type: password
  password: "${auth}"
EOF_HYSTERIA
  cat >"${XRAY_ROOT}/client.yaml" <<EOF_HYSTERIA_CLIENT
proxies:
  - name: hosted-hysteria2
    type: hysteria2
    server: ${ENDPOINT_IP}
    port: ${port}
    password: ${auth}
    sni: hy2.example.com
    alpn: [h3]
EOF_HYSTERIA_CLIENT
  chmod 0600 "${config}" "${XRAY_ROOT}/client.yaml" "${XRAY_ROOT}/ca.key" "${XRAY_ROOT}/server.key"
  guest_exec install -D -m 0644 /run/podlaz-synthetic-xray/ca.crt /usr/local/share/ca-certificates/podlaz-synthetic-ca.crt
  guest_exec update-ca-certificates >/dev/null
  printf 'hysteria-reference-phase=ca-installed\n'
  "${reference_binary}" server -c "${config}" >"${XRAY_ROOT}/server.log" 2>&1 &
  XRAY_PID=$!
  for _ in $(seq 1 100); do
    if ss -H -lun | awk '{print $4}' | grep -Fx "${ENDPOINT_IP}:${port}" >/dev/null; then break; fi
    kill -0 "${XRAY_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  ss -H -lun | awk '{print $4}' | grep -Fx "${ENDPOINT_IP}:${port}" >/dev/null
  printf 'hysteria-reference-phase=udp-bound\n'
  local probe_port probe_config="${XRAY_ROOT}/client-check.json"
  probe_port="$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)"
  cat >"${probe_config}" <<EOF_HYSTERIA_PROBE
{
  "log": {"loglevel": "warning"},
  "inbounds": [{
    "listen": "127.0.0.1", "port": ${probe_port}, "protocol": "socks",
    "settings": {"auth": "noauth"}
  }],
  "outbounds": [{
    "protocol": "hysteria",
    "settings": {"version": 2, "address": "${ENDPOINT_IP}", "port": ${port}},
    "streamSettings": {
      "network": "hysteria", "security": "tls",
      "hysteriaSettings": {"version": 2, "auth": "${auth}"},
      "tlsSettings": {"serverName": "hy2.example.com", "alpn": ["h3"], "certificates": [{"usage": "verify", "certificateFile": "${XRAY_ROOT}/ca.crt"}]}
    }
  }]
}
EOF_HYSTERIA_PROBE
  chmod 0600 "${probe_config}"
  SSL_CERT_FILE="${XRAY_ROOT}/ca.crt" "${xray_binary}" run -config "${probe_config}" >"${XRAY_ROOT}/client-check.log" 2>&1 &
  XRAY_PROBE_PID=$!
  for _ in $(seq 1 100); do
    if ss -H -ltn | awk '{print $4}' | grep -Fx "127.0.0.1:${probe_port}" >/dev/null; then break; fi
    kill -0 "${XRAY_PROBE_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  ss -H -ltn | awk '{print $4}' | grep -Fx "127.0.0.1:${probe_port}" >/dev/null || return 1
  local backend_port
  backend_port="$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)"
  install -d -m 0700 "${XRAY_ROOT}/probe-public"
  printf 'podlaz synthetic transport probe\n' >"${XRAY_ROOT}/probe-public/index.html"
  python3 -m http.server "${backend_port}" --bind 127.0.0.1 --directory "${XRAY_ROOT}/probe-public" >"${XRAY_ROOT}/probe-http.log" 2>&1 &
  XRAY_HTTP_PID=$!
  for _ in $(seq 1 100); do
    if ss -H -ltn | awk '{print $4}' | grep -Fx "127.0.0.1:${backend_port}" >/dev/null; then break; fi
    kill -0 "${XRAY_HTTP_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  local probe_code=0
  timeout 35 curl -4 -vfsS --noproxy "" --socks5-hostname "127.0.0.1:${probe_port}" --max-time 25 -o /dev/null "http://127.0.0.1:${backend_port}/" >"${XRAY_ROOT}/client-check-curl.log" 2>&1 || probe_code=$?
  if (( probe_code != 0 )); then
    printf 'hysteria-fixture-probe-exit=%d\n' "${probe_code}"
    for spec in "SOCKS5 request granted|socks_granted" "SOCKS5 request failed|socks_rejected" "Proxy CONNECT aborted|proxy_aborted" "Empty reply from server|empty_reply" "Recv failure|connection_reset" "HTTP/1.0 200|http_ok" "HTTP/1.1 200|http_ok"; do
      local marker="${spec%%|*}" label="${spec#*|}"
      if grep -qF -- "${marker}" "${XRAY_ROOT}/client-check-curl.log"; then
        printf 'hysteria-fixture-phase=%s\n' "${label}"
      fi
    done
    if grep -qF 'GET / HTTP/' "${XRAY_ROOT}/probe-http.log"; then
      printf 'hysteria-fixture-backend=reached\n'
    else
      printf 'hysteria-fixture-backend=not_reached\n'
    fi

    for signature in "SSL certificate problem" "certificate" "SOCKS" "socks" "Operation timed out" "Connection refused" "Empty reply" "HTTP" "Could not resolve" "Failed to connect"; do
      if grep -qiF -- "${signature}" "${XRAY_ROOT}/client-check-curl.log"; then
        printf 'hysteria-fixture-curl-class=%s\n' "${signature// /_}"
      fi
    done
    for signature in "certificate" "handshake" "authentication" "timeout" "failed to dial" "failed to send" "no route" "network is unreachable" "connection refused" "tls" "hysteria" "quic"; do
      if grep -qiF -- "${signature}" "${XRAY_ROOT}/client-check.log"; then
        printf 'hysteria-fixture-client-class=%s\n' "${signature// /_}"
      fi
      if grep -qiF -- "${signature}" "${XRAY_ROOT}/server.log"; then
        printf 'hysteria-fixture-server-class=%s\n' "${signature// /_}"
      fi
    done
    printf 'hysteria-fixture-direct-transport=fail\n'
    return 1
  fi
  printf 'hysteria-fixture-direct-transport=pass\n'
  kill "${XRAY_PROBE_PID}" >/dev/null 2>&1 || true
  wait "${XRAY_PROBE_PID}" >/dev/null 2>&1 || true
  XRAY_PROBE_PID=""
}

qualify_synthetic_typed_direct() {
  local protocol="$1" xray_binary="$2" endpoint_port="$3" auth="$4"
  local probe_port backend_port probe_config="${XRAY_ROOT}/${protocol}-probe.json" probe_result=0 outbound_settings stream_settings
  probe_port="$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)"
  backend_port="$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)"
  case "${protocol}" in
    vmess)
      outbound_settings="{\"address\":\"${ENDPOINT_IP}\",\"port\":${endpoint_port},\"id\":\"${auth}\",\"security\":\"auto\"}"
      stream_settings='{"network":"raw","security":"none"}'
      ;;
    trojan)
      outbound_settings="{\"address\":\"${ENDPOINT_IP}\",\"port\":${endpoint_port},\"password\":\"${auth}\"}"
      stream_settings="{\"network\":\"raw\",\"security\":\"tls\",\"tlsSettings\":{\"serverName\":\"trojan.example.com\",\"certificates\":[{\"usage\":\"verify\",\"certificateFile\":\"${XRAY_ROOT}/ca.crt\"}]}}"
      ;;
    *) return 1 ;;
  esac
  cat >"${probe_config}" <<EOF_TYPED_PROBE
{
  "log": {"loglevel": "warning"},
  "inbounds": [{
    "listen": "127.0.0.1", "port": ${probe_port},
    "protocol": "socks", "settings": {"auth": "noauth"}
  }],
  "outbounds": [{
    "protocol": "${protocol}",
    "settings": ${outbound_settings},
    "streamSettings": ${stream_settings}
  }]
}
EOF_TYPED_PROBE
  chmod 0600 "${probe_config}"
  "${xray_binary}" run -test -config "${probe_config}" >"${XRAY_ROOT}/${protocol}-probe-test.log" 2>&1 || return 1
  "${xray_binary}" run -config "${probe_config}" >"${XRAY_ROOT}/${protocol}-probe-client.log" 2>&1 &
  XRAY_PROBE_PID=$!
  install -d -m 0700 "${XRAY_ROOT}/probe-web"
  printf 'synthetic typed direct probe\n' >"${XRAY_ROOT}/probe-web/index.html"
  python3 - "${backend_port}" >"${XRAY_ROOT}/${protocol}-probe-http.log" 2>&1 <<'PY' &
from http.server import BaseHTTPRequestHandler, HTTPServer
import sys
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        body=b"synthetic typed direct probe\\n"
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)
        self.wfile.flush()
    def log_message(self, fmt, *args):
        if fmt.startswith('"%s"'):
            print("backend_request=received", flush=True)
HTTPServer(("127.0.0.1",int(sys.argv[1])),Handler).serve_forever()
PY
  XRAY_HTTP_PID=$!
  for _ in $(seq 1 100); do
    if ss -H -ltn | awk '{print $4}' | grep -Fx "127.0.0.1:${probe_port}" >/dev/null &&
       ss -H -ltn | awk '{print $4}' | grep -Fx "127.0.0.1:${backend_port}" >/dev/null; then
      break
    fi
    kill -0 "${XRAY_PROBE_PID}" >/dev/null 2>&1 || return 1
    kill -0 "${XRAY_HTTP_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  if timeout 10 curl -4 -fsS --noproxy "" --max-time 5 \
    -o /dev/null "http://127.0.0.1:${backend_port}/"; then
    printf '%s-fixture-local-backend=pass\n' "${protocol}"
  else
    printf '%s-fixture-local-backend=fail\n' "${protocol}"
    return 1
  fi
  timeout 35 curl -4 -vfsS --noproxy "" --socks5-hostname "127.0.0.1:${probe_port}" --max-time 25 \
    -o /dev/null "http://127.0.0.1:${backend_port}/" >"${XRAY_ROOT}/${protocol}-probe-curl.log" 2>&1 || probe_result=$?
  if (( probe_result != 0 )); then
    printf '%s-fixture-direct-transport=fail\n' "${protocol}"
    printf '%s-fixture-probe-exit=%d\n' "${protocol}" "${probe_result}"
    if grep -qF 'SOCKS5 request granted' "${XRAY_ROOT}/${protocol}-probe-curl.log"; then
      printf '%s-fixture-socks=granted\n' "${protocol}"
    else
      printf '%s-fixture-socks=not_granted\n' "${protocol}"
    fi
    if grep -qF 'backend_request=received' "${XRAY_ROOT}/${protocol}-probe-http.log"; then
      printf '%s-fixture-backend=reached\n' "${protocol}"
    else
      printf '%s-fixture-backend=not_reached\n' "${protocol}"
    fi
    for signature in "failed to dial" "failed to read" "failed to send" "invalid user" "not authenticated" "connection refused" "context canceled" "timeout" "proxy/vmess"; do
      if grep -qiF -- "${signature}" "${XRAY_ROOT}/${protocol}-probe-client.log"; then
        printf '%s-fixture-client-class=%s\n' "${protocol}" "${signature// /_}"
      fi
      if grep -qiF -- "${signature}" "${XRAY_ROOT}/server.log"; then
        printf '%s-fixture-server-class=%s\n' "${protocol}" "${signature// /_}"
      fi
    done
    return 1
  fi
  printf '%s-fixture-direct-transport=pass\n' "${protocol}"
  kill "${XRAY_PROBE_PID}" "${XRAY_HTTP_PID}" >/dev/null 2>&1 || true
  wait "${XRAY_PROBE_PID}" >/dev/null 2>&1 || true
  wait "${XRAY_HTTP_PID}" >/dev/null 2>&1 || true
  XRAY_PROBE_PID=""
  XRAY_HTTP_PID=""
}

start_synthetic_typed_reference_endpoint() {
  local protocol="$1" port="$2" uuid="$3" password="$4"
  local root="${XRAY_ROOT}/reference" asset url digest binary config="${XRAY_ROOT}/server.json"
  install -d -m 0700 "${root}"
  # Verified GitHub Release v1.14.2 asset digest. Avoid the unauthenticated
  # release metadata API, which becomes rate-limited under parallel hosted CI.
  asset="sing-box-1.14.2-linux-amd64.tar.gz"
  digest="a684484d7477d1437282ee411f4d131d0340aaad60a7868841ebd5d87dd8a0c6"
  url="https://github.com/SagerNet/sing-box/releases/download/v1.14.2/${asset}"
  curl --fail --location --proto '=https' --tlsv1.2 --silent --show-error --retry 3 \
    --output "${root}/reference.tar.gz" "${url}"
  printf '%s  %s\n' "${digest}" "${root}/reference.tar.gz" | sha256sum --check --status
  tar -xzf "${root}/reference.tar.gz" -C "${root}"
  binary="$(find "${root}" -type f -name sing-box -print -quit)"
  [[ -n "${binary}" && -f "${binary}" ]] || return 1
  chmod 0700 "${binary}"
  jq -n --arg protocol "${protocol}" --arg listen "${ENDPOINT_IP}" \
    --argjson port "${port}" --arg uuid "${uuid}" --arg password "${password}" \
    --arg cert "${XRAY_ROOT}/server.crt" --arg key "${XRAY_ROOT}/server.key" '
    {
      log: {level:"warn"},
      inbounds: [
        (if $protocol == "vmess" then {
          type:"vmess",listen:$listen,listen_port:$port,
          users:[{name:"synthetic",uuid:$uuid,alterId:0}]
        } else {
          type:"trojan",listen:$listen,listen_port:$port,
          users:[{name:"synthetic",password:$password}],
          tls:{enabled:true,server_name:"trojan.example.com",
               certificate_path:$cert,key_path:$key}
        } end)
      ],
      outbounds:[{type:"direct"}]
    }' >"${config}"
  chmod 0600 "${config}"
  "${binary}" check -c "${config}" >"${XRAY_ROOT}/config-test.log" 2>&1
  "${binary}" run -c "${config}" >"${XRAY_ROOT}/server.log" 2>&1 &
  XRAY_PID=$!
  for _ in $(seq 1 100); do
    if ss -H -ltn | awk '{print $4}' | grep -Fx "${ENDPOINT_IP}:${port}" >/dev/null; then break; fi
    kill -0 "${XRAY_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  ss -H -ltn | awk '{print $4}' | grep -Fx "${ENDPOINT_IP}:${port}" >/dev/null || return 1
  printf 'independent-synthetic-reference=verified\n'
}

configure_transition_endpoints() {
  local config="$1" second_uuid="$2" invalid_uuid="$3" port="$4" first_uuid
  first_uuid="$(jq -er '.inbounds[0].settings.clients[0].id' "${config}")"
  # Sharing a port isolates address selection. Each listener accepts only its
  # own profile, so a stale A address cannot carry a successful B session.
  jq --arg ip "${SECOND_ENDPOINT_IP}" --arg uuid "${second_uuid}" '
    .inbounds += [(.inbounds[0] | .listen = $ip | .settings.clients = [{id:$uuid}])]
  ' "${config}" >"${config}.new"
  mv "${config}.new" "${config}"
  printf 'vless://%s@%s:%s?type=tcp&security=none&encryption=none#hosted-synthetic-b\n' \
    "${second_uuid}" "${SECOND_ENDPOINT_IP}" "${port}" >"${XRAY_ROOT}/second-client-uri"
  # Keep a same-address negative control for rollback of a rejected credential.
  printf 'vless://%s@%s:%s?type=tcp&security=none&encryption=none#hosted-synthetic-rejected\n' \
    "${invalid_uuid}" "${ENDPOINT_IP}" "${port}" >"${XRAY_ROOT}/rejected-client-uri"
  # A's valid credential must fail on B. Reusing the stale A address here
  # would otherwise falsely report this switch as successful.
  printf 'vless://%s@%s:%s?type=tcp&security=none&encryption=none#hosted-synthetic-rejected-b\n' \
    "${first_uuid}" "${SECOND_ENDPOINT_IP}" "${port}" >"${XRAY_ROOT}/rejected-b-client-uri"
  chmod 0600 "${XRAY_ROOT}/second-client-uri" "${XRAY_ROOT}/rejected-client-uri" "${XRAY_ROOT}/rejected-b-client-uri"
}

start_synthetic_xray_endpoint() {
  local extract="${XRAY_ROOT}/package" config="${XRAY_ROOT}/server.json" uuid port
  install -d -m 0700 "${XRAY_ROOT}" "${extract}"
  dpkg-deb -x "${CANDIDATE_DEB}" "${extract}"
  if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == hysteria2 ]]; then
    start_synthetic_hysteria2_endpoint "${extract}/usr/lib/podlaz/xray"
    return
  fi
  uuid="$("${extract}/usr/lib/podlaz/xray" uuid | tr -d '[:space:]')"
  [[ "${uuid}" =~ ^[0-9a-fA-F-]{36}$ ]] || return 1
  port="$(python3 - "${ENDPOINT_IP}" <<'PY'
import socket, sys
sock = socket.socket()
sock.bind((sys.argv[1], 0))
print(sock.getsockname()[1])
sock.close()
PY
)"
  local inbound_protocol inbound_settings client_uri credential encoded
  case "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" in
    vless)
      inbound_protocol=vless
      inbound_settings="{\"clients\":[{\"id\":\"${uuid}\"}],\"decryption\":\"none\"}"
      client_uri="vless://${uuid}@${ENDPOINT_IP}:${port}?type=tcp&security=none&encryption=none#hosted-synthetic"
      ;;
    vmess)
      inbound_protocol=vmess
      inbound_settings="{\"users\":[{\"id\":\"${uuid}\",\"level\":0}]}"
      encoded="$(printf '{"v":"2","ps":"hosted-synthetic","add":"%s","port":"%s","id":"%s","aid":0,"scy":"auto","net":"tcp","tls":"none"}' "${ENDPOINT_IP}" "${port}" "${uuid}" | base64 -w0)"
      client_uri="vmess://${encoded}"
      ;;
    trojan)
      inbound_protocol=trojan
      credential="$(openssl rand -hex 24)"
      inbound_settings="{\"users\":[{\"password\":\"${credential}\"}]}"
      openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 1 \
        -keyout "${XRAY_ROOT}/ca.key" -out "${XRAY_ROOT}/ca.crt" \
        -subj "/CN=Podlaz Synthetic Trojan CA" \
        -addext "basicConstraints=critical,CA:TRUE" >"${XRAY_ROOT}/ca.log" 2>&1
      openssl req -new -newkey rsa:2048 -nodes -sha256 \
        -keyout "${XRAY_ROOT}/server.key" -out "${XRAY_ROOT}/server.csr" \
        -subj "/CN=trojan.example.com" >"${XRAY_ROOT}/server-csr.log" 2>&1
      printf 'subjectAltName=DNS:trojan.example.com\nkeyUsage=digitalSignature\nextendedKeyUsage=serverAuth\n' >"${XRAY_ROOT}/server.ext"
      openssl x509 -req -sha256 -in "${XRAY_ROOT}/server.csr" \
        -CA "${XRAY_ROOT}/ca.crt" -CAkey "${XRAY_ROOT}/ca.key" \
        -CAcreateserial -days 1 -out "${XRAY_ROOT}/server.crt" \
        -extfile "${XRAY_ROOT}/server.ext" >"${XRAY_ROOT}/server-cert.log" 2>&1
      guest_exec install -D -m 0644 /run/podlaz-synthetic-xray/ca.crt /usr/local/share/ca-certificates/podlaz-synthetic-ca.crt
      guest_exec update-ca-certificates >/dev/null
      client_uri="trojan://${credential}@${ENDPOINT_IP}:${port}?security=tls&type=tcp&sni=trojan.example.com#hosted-synthetic"
      ;;
    shadowsocks)
      inbound_protocol=shadowsocks
      credential="$(openssl rand -hex 24)"
      inbound_settings="{\"method\":\"aes-128-gcm\",\"password\":\"${credential}\",\"network\":\"tcp,udp\"}"
      encoded="$(printf 'aes-128-gcm:%s' "${credential}" | base64 -w0)"
      client_uri="ss://${encoded}@${ENDPOINT_IP}:${port}#hosted-synthetic"
      ;;
    *) return 1 ;;
  esac
  local server_stream_settings='{"security":"none"}'
  if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == trojan ]]; then
    server_stream_settings="{\"security\":\"tls\",\"tlsSettings\":{\"certificates\":[{\"certificateFile\":\"${XRAY_ROOT}/server.crt\",\"keyFile\":\"${XRAY_ROOT}/server.key\"}]}}"
  fi
  cat >"${config}" <<EOF_XRAY
{
  "log": {"loglevel": "warning"},
  "inbounds": [{
    "listen": "${ENDPOINT_IP}",
    "port": ${port},
    "protocol": "${inbound_protocol}",
    "settings": ${inbound_settings},
    "streamSettings": ${server_stream_settings}
  }],
  "outbounds": [{"protocol": "freedom", "settings": {}}]
}
EOF_XRAY
  if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == vless && "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]]; then
    local second_uuid invalid_uuid
    second_uuid="$("${extract}/usr/lib/podlaz/xray" uuid | tr -d '[:space:]')"
    invalid_uuid="$("${extract}/usr/lib/podlaz/xray" uuid | tr -d '[:space:]')"
    [[ "${second_uuid}" != "${uuid}" && "${invalid_uuid}" != "${uuid}" && "${invalid_uuid}" != "${second_uuid}" ]] || return 1
    configure_transition_endpoints "${config}" "${second_uuid}" "${invalid_uuid}" "${port}"
  fi
  printf '%s\n' "${client_uri}" >"${XRAY_ROOT}/client-uri"
  chmod 0600 "${XRAY_ROOT}/client-uri"
  if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == vmess || "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == trojan ]]; then
    start_synthetic_typed_reference_endpoint "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" "${port}" "${uuid}" "${credential:-}"
    if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == vmess ]]; then
      qualify_synthetic_typed_direct vmess "${extract}/usr/lib/podlaz/xray" "${port}" "${uuid}"
    else
      qualify_synthetic_typed_direct trojan "${extract}/usr/lib/podlaz/xray" "${port}" "${credential}"
    fi
    return
  fi
  chmod 0600 "${config}"
  "${extract}/usr/lib/podlaz/xray" run -test -config "${config}" >"${XRAY_ROOT}/config-test.log" 2>&1
  "${extract}/usr/lib/podlaz/xray" run -config "${config}" >"${XRAY_ROOT}/server.log" 2>&1 &
  XRAY_PID=$!
  for _ in $(seq 1 100); do
    if ss -H -ltn | awk '{print $4}' | grep -Fx "${ENDPOINT_IP}:${port}" >/dev/null &&
       { [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" != true ]] || ss -H -ltn | awk '{print $4}' | grep -Fx "${SECOND_ENDPOINT_IP}:${port}" >/dev/null; }; then
      break
    fi
    kill -0 "${XRAY_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  ss -H -ltn | awk '{print $4}' | grep -Fx "${ENDPOINT_IP}:${port}" >/dev/null || return 1
  if [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]]; then
    ss -H -ltn | awk '{print $4}' | grep -Fx "${SECOND_ENDPOINT_IP}:${port}" >/dev/null || return 1
  fi
  if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == vmess ]]; then
    qualify_synthetic_typed_direct vmess "${extract}/usr/lib/podlaz/xray" "${port}" "${uuid}"
  elif [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == trojan ]]; then
    qualify_synthetic_typed_direct trojan "${extract}/usr/lib/podlaz/xray" "${port}" "${credential}"
  fi
}

install_tun_authorization() {
  local rule_tmp
  rule_tmp="$(mktemp "${PRIVATE_ROOT}/tun-polkit.XXXXXX")"
  cat >"${rule_tmp}" <<'EOF_RULE'
polkit.addRule(function(action, subject) {
    if (subject.user == "e2e" &&
        (action.id == "io.github.aidarkhusainov.podlaz.connect-tun" ||
         action.id == "io.github.aidarkhusainov.podlaz.disconnect" ||
         action.id == "io.github.aidarkhusainov.podlaz.configure-autostart")) {
        return polkit.Result.YES;
    }
});
EOF_RULE
  sudo -n install -D -m 0644 "${rule_tmp}" "${GUEST_ROOT}${TUN_RULE}"
  rm -f "${rule_tmp}"
  sleep 1
}

run_guest_user() {
  guest_exec runuser -u e2e -- env \
    XDG_CONFIG_HOME="${GUEST_XDG}/config" \
    XDG_STATE_HOME="${GUEST_XDG}/state" \
    XDG_CACHE_HOME="${GUEST_XDG}/cache" \
    "$@"
}

install_proxy_qualification_authorization() {
  local rule_tmp
  rule_tmp="$(mktemp "${PRIVATE_ROOT}/proxy-polkit.XXXXXX")"
  cat >"${rule_tmp}" <<'EOF_RULE'
polkit.addRule(function(action, subject) {
    if (subject.user == "e2e" &&
        action.id == "io.github.aidarkhusainov.podlaz.connect-proxy-only") {
        return polkit.Result.YES;
    }
});
EOF_RULE
  sudo -n install -D -m 0644 "${rule_tmp}" "${GUEST_ROOT}/etc/polkit-1/rules.d/50-podlaz-hosted-proxy-qualification.rules"
  rm -f "${rule_tmp}"
  sleep 1
}

qualify_explicit_proxy_only() {
  local selector
  selector="$(guest_exec cat "${GUEST_PRIVATE}/profile-selector")"
  [[ -n "${selector}" ]] || return 1
  install_proxy_qualification_authorization
  mark_failure product proxy_only.connect
  run_guest_user /usr/bin/podlaz debug proxy "${selector}" >"${PRIVATE_ROOT}/proxy-connect.stdout" 2>"${PRIVATE_ROOT}/proxy-connect.stderr"
  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/proxy-status.stdout" 2>"${PRIVATE_ROOT}/proxy-status.stderr"
  grep -Fx 'Status: Connected' "${PRIVATE_ROOT}/proxy-status.stdout" >/dev/null
  grep -Fx 'Protection: Proxy only' "${PRIVATE_ROOT}/proxy-status.stdout" >/dev/null
  python3 "${REPO_ROOT}/scripts/e2e/lib/tun_soak_status.py" classify \
    --stdout-file "${PRIVATE_ROOT}/proxy-status.stdout" --exit-code 0 | grep -Fxq 'invalid-status'
  # Verify the reduced-protection mode does not acquire any privileged
  # TUN/route/rule/DNS/firewall or NetworkManager state while active.
  assert_guest_network_baseline_restored
  assert_foreign_sentinel
  record_evidence proxy_only.connect pass
  mark_failure product proxy_only.data_plane
  guest_exec timeout 35 curl -4 -fsS --noproxy "" --socks5-hostname 127.0.0.1:1080 --max-time 30 -o /dev/null https://example.com/
  record_evidence proxy_only.data_plane pass
  mark_failure product proxy_only.disconnect
  run_guest_user /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/proxy-disconnect.stdout" 2>"${PRIVATE_ROOT}/proxy-disconnect.stderr"
  wait_guest_status clean-inactive 80
  assert_guest_network_baseline_restored
  assert_foreign_sentinel
  record_evidence proxy_only.clean_disconnect pass
}

wait_guest_status() {
  local target="$1" attempts="$2"
  for _ in $(seq 1 "${attempts}"); do
    if guest_exec /bin/bash -lc "curl --fail --silent --show-error --max-time 5 --unix-socket /run/podlaz/podlazd.sock http://localhost/v1/status >${GUEST_PRIVATE}/status.json 2>/dev/null && python3 /workspace/scripts/e2e/lib/daemon_status_semantics.py '${target}' ${GUEST_PRIVATE}/status.json" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

capture_guest_network_snapshot() {
  local prefix="$1"
  guest_exec ip -4 -j addr show | jq -S . >"${prefix}.addr.json"
  guest_exec ip -4 -j route show table all | jq -S . >"${prefix}.routes.json"
  guest_exec ip -4 -j rule show | jq -S . >"${prefix}.rules.json"
  guest_exec nft -j list ruleset | jq -S . >"${prefix}.nft.json"
  guest_exec /bin/bash -lc 'nmcli -t -f NAME,UUID,TYPE,DEVICE connection show --active | LC_ALL=C sort' >"${prefix}.nm.txt"
  guest_exec /bin/bash -lc '{ resolvectl dns; resolvectl domain; resolvectl default-route; }' >"${prefix}.resolved.txt"
  chmod 0600 "${prefix}."*
}

capture_guest_network_baseline() {
  capture_guest_network_snapshot "${PRIVATE_ROOT}/guest-baseline"
}

assert_guest_network_baseline_restored() {
  local before="${PRIVATE_ROOT}/guest-baseline" after="${PRIVATE_ROOT}/guest-after" suffix
  capture_guest_network_snapshot "${after}"
  for suffix in addr.json routes.json rules.json nft.json nm.txt resolved.txt; do
    cmp -s "${before}.${suffix}" "${after}.${suffix}" || return 1
  done
}

create_foreign_sentinel() {
  ! guest_exec nft list table inet "${FOREIGN_NFT_TABLE}" >/dev/null 2>&1 || return 1
  guest_exec nft add table inet "${FOREIGN_NFT_TABLE}"
}

assert_foreign_sentinel() {
  guest_exec nft list table inet "${FOREIGN_NFT_TABLE}" >/dev/null 2>&1
}

assert_ordinary_user_boundary() {
  local code
  guest_exec /bin/bash -lc '! id -nG e2e | tr " " "\n" | grep -Fx podlaz >/dev/null'
  # Expansion is intentionally evaluated by guest bash.
  # shellcheck disable=SC2016
  guest_exec /bin/bash -lc '[[ "$(stat -c "%U:%G:%a" /run/podlaz/podlazd.sock)" == "root:podlaz:660" ]]'
  guest_exec runuser -u e2e -- python3 -c 'import errno,socket; s=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM); ok=False
try:
 s.connect("/run/podlaz/podlazd.sock")
except OSError as exc:
 ok=exc.errno in (errno.EACCES,errno.EPERM)
finally:
 s.close()
raise SystemExit(0 if ok else 1)'
  set +e
  guest_exec /bin/bash -lc "selector=\$(cat ${GUEST_PRIVATE}/profile-selector); runuser -u e2e -- env XDG_CONFIG_HOME='${GUEST_XDG}/config' XDG_STATE_HOME='${GUEST_XDG}/state' XDG_CACHE_HOME='${GUEST_XDG}/cache' /usr/bin/podlaz debug proxy \"\${selector}\" >${GUEST_PRIVATE}/proxy-only.stdout 2>${GUEST_PRIVATE}/proxy-only.stderr"
  code=$?
  set -e
  [[ "${code}" == 1 ]] || return 1
  guest_exec grep -Eq 'authorization (denied|unavailable)' "${GUEST_PRIVATE}/proxy-only.stderr" >/dev/null
  wait_guest_status clean-inactive 20
}

assert_persisted_tun_address_present() {
  guest_exec python3 - /run/podlaz/transactions <<'PY'
import glob
import ipaddress
import json
import socket
import subprocess
import sys

paths = sorted(glob.glob(sys.argv[1].rstrip("/") + "/*.json"))
committed = []
for path in paths:
    with open(path, encoding="utf-8") as handle:
        tx = json.load(handle)
    if tx.get("owner") == "podlaz" and tx.get("mode") == "tun" and tx.get("state") == "committed":
        committed.append(tx)
if len(committed) != 1:
    raise SystemExit(f"expected one committed TUN transaction, found {len(committed)}")
desired = (committed[0].get("desired_plan") or {}).get("tun_address") or {}
interface = str(desired.get("interface_name") or "")
cidr = str(desired.get("cidr") or "")
if desired.get("owner") != "podlaz:tun-address" or desired.get("family") != "ipv4":
    raise SystemExit("persisted TUN address ownership is invalid")
if interface != "podlaz0" or not cidr:
    raise SystemExit("persisted TUN address identity is incomplete")
try:
    expected = ipaddress.ip_interface(cidr)
except ValueError as exc:
    raise SystemExit("persisted TUN address is invalid") from exc
if expected.version != 4:
    raise SystemExit("persisted TUN address is not IPv4")
link_index = desired.get("link_index")
if not isinstance(link_index, int) or link_index <= 0 or desired.get("link_kind") != "tun":
    raise SystemExit("persisted TUN link identity is incomplete")
if socket.if_nametoindex(interface) != link_index:
    raise SystemExit("live TUN ifindex differs from persisted authority")
result = subprocess.run(
    ["ip", "-4", "-j", "address", "show", "dev", interface],
    check=True,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
    text=True,
)
links = json.loads(result.stdout)
observed = set()
for link in links:
    for info in link.get("addr_info", []):
        if info.get("family") != "inet":
            continue
        local = info.get("local")
        prefix = info.get("prefixlen")
        if local is not None and prefix is not None:
            observed.add(str(ipaddress.ip_interface(f"{local}/{prefix}")))
if str(expected) not in observed:
    raise SystemExit(f"persisted TUN address is absent: {expected}")
PY
}

assert_verified_active_authority() {
  guest_exec ip link show dev podlaz0 >/dev/null
  assert_persisted_tun_address_present
  # Capture live composition into guest-private files, then compare it to the
  # exact persisted active transaction and current-boot Network Session.
  guest_exec /bin/bash -lc "resolvectl dns >'${GUEST_PRIVATE}/resolved-dns.txt'"
  guest_exec /bin/bash -lc "resolvectl domain >'${GUEST_PRIVATE}/resolved-domain.txt'"
  guest_exec /bin/bash -lc "resolvectl default-route >'${GUEST_PRIVATE}/resolved-default-route.txt'"
  guest_exec /bin/bash -lc "nft -j list ruleset >'${GUEST_PRIVATE}/nft-ruleset.json'"
  guest_exec python3 "${ACTIVE_AUTHORITY_HELPER}" \
    --status "${GUEST_PRIVATE}/status.json" \
    --transactions /run/podlaz/transactions \
    --session /run/podlaz/network-session-continuation.json \
    --boot-id /proc/sys/kernel/random/boot_id \
    --runtime-config /run/podlaz/generated/xray.json \
    --resolved-dns "${GUEST_PRIVATE}/resolved-dns.txt" \
    --resolved-domain "${GUEST_PRIVATE}/resolved-domain.txt" \
    --resolved-default-route "${GUEST_PRIVATE}/resolved-default-route.txt" \
    --nft-ruleset "${GUEST_PRIVATE}/nft-ruleset.json"
  # Expansion is intentionally evaluated by guest bash.
  # shellcheck disable=SC2016
  guest_exec /bin/bash -lc 'daemon="$(systemctl show -p MainPID --value podlazd.service)"; found=false; for pid in $(pgrep -P "$daemon" 2>/dev/null || true); do if [[ "$(readlink -f "/proc/${pid}/exe" 2>/dev/null || true)" == /usr/lib/podlaz/xray ]]; then found=true; fi; done; "$found"'
  guest_exec python3 "${HOSTED_NETWORK_AUTHORITY_HELPER}" snapshot /run/podlaz/transactions "${GUEST_MANIFEST}" >/dev/null
  guest_exec jq -e '(.routes | length) > 0 and (.rules | length) > 0' "${GUEST_MANIFEST}" >/dev/null
  guest_exec python3 "${HOSTED_NETWORK_AUTHORITY_HELPER}" verify-present "${GUEST_MANIFEST}" >/dev/null
  assert_foreign_sentinel
}

run_active_traffic_checks() {
  guest_exec resolvectl flush-caches
  guest_exec timeout 20 getent ahostsv4 example.com >/dev/null
  record_evidence tun.system_dns pass
  guest_exec timeout 30 curl -4 -fsS -o /dev/null https://example.com/
  record_evidence tun.https_tls pass
}

run_tun_doctor() {
  local doctor_code doctor_state
  set +e
  run_guest_user timeout 90 /usr/bin/podlaz debug doctor --tun --json >"${PRIVATE_ROOT}/doctor.json" 2>"${PRIVATE_ROOT}/doctor.stderr"
  doctor_code=$?
  set -e
  (( doctor_code == 0 )) || return 1
  doctor_state="$(python3 - "${PRIVATE_ROOT}/doctor.json" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    report = json.load(handle)
if report.get("schema_version") != 1:
    raise SystemExit("unexpected doctor schema")
status = report.get("status")
if status == "healthy":
    print("pass")
    raise SystemExit(0)
if status != "degraded":
    raise SystemExit("doctor status is not acceptable")
allowed_advisory = {"https_partial_failure", "doh_partial_failure", "ipv6_not_present"}
if report.get("primary_classification") not in allowed_advisory:
    raise SystemExit("doctor degradation is not a canonical advisory classification")
if report.get("errors"):
    raise SystemExit("doctor degraded report contains errors")
print("observed")
PY
)" || return 1
  record_evidence tun.doctor "${doctor_state}"
}


# The installed-package transition suite runs only in the standard VLESS guest.
# Each profile has a distinct durable ID. No private diagnostics leave the guest.
assert_transition_verified_active() {
  local expected_profile="$1" expected_session="$2" expected_table="$3" expected_address="${4:-${ENDPOINT_IP}}"
  wait_guest_status verified-active 150 || return 1
  [[ "$(guest_exec jq -er '.profile_id' "${GUEST_PRIVATE}/status.json")" == "${expected_profile}" ]] || return 1
  [[ "$(guest_exec jq -er '.session_id' /run/podlaz/network-session-continuation.json)" == "${expected_session}" ]] || return 1
  [[ "$(guest_exec jq -er '.protection.table' /run/podlaz/network-session-continuation.json)" == "${expected_table}" ]] || return 1
  assert_verified_active_authority || return 1
  # jq expands its own $ip variable from --arg.
  # shellcheck disable=SC2016
  guest_exec jq -e --arg ip "${expected_address}" '
    [.outbounds[] | select(.tag == "podlaz-tun-proxy" and .protocol == "vless") | .settings.vnext[].address] == [$ip]
  ' /run/podlaz/generated/xray.json >/dev/null || return 1
  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/transition-status.stdout" 2>"${PRIVATE_ROOT}/transition-status.stderr" || return 1
  grep -Fx 'Status: Connected' "${PRIVATE_ROOT}/transition-status.stdout" >/dev/null || return 1
  grep -Fx 'Protection: Active' "${PRIVATE_ROOT}/transition-status.stdout" >/dev/null || return 1
  assert_foreign_sentinel
}

# A local Unix-socket relay proves that a full protected commit can finish
# successfully even though the initiating CLI never receives its HTTP reply.
# The relay runs as the same unprivileged user, so authorization is unchanged.
qualify_lost_lifecycle_response() {
  local first_selector="$1" second_selector="$2" second_id="$3" session_id="$4" table_id="$5"
  local dir="${GUEST_PRIVATE}/lifecycle-response-drop"
  local marker="${dir}/committed"
  local active_tx failed_rc

  guest_exec install -d -o e2e -g e2e -m 0700 "${dir}"
  guest_exec rm -f "${dir}/podlazd.sock" "${marker}"
  mark_failure product transition.lost_response_committed
  guest_exec runuser -u e2e -- python3 /workspace/scripts/e2e/lib/lifecycle_response_drop.py \
    "${dir}/podlazd.sock" @podlazd "${marker}" \
    >"${PRIVATE_ROOT}/lost-response-proxy.stdout" 2>"${PRIVATE_ROOT}/lost-response-proxy.stderr" &
  TRANSITION_PROXY_PID=$!
  local attempt
  for attempt in $(seq 1 300); do
    if guest_exec test -S "${dir}/podlazd.sock" >/dev/null 2>&1; then break; fi
    kill -0 "${TRANSITION_PROXY_PID}" >/dev/null 2>&1 || return 1
    sleep 0.1
  done
  guest_exec test -S "${dir}/podlazd.sock" || return 1

  set +e
  run_guest_user env PODLAZ_RUNTIME_DIR="${dir}" python3 "${TRANSITION_PROBE}" "${GUEST_IF}" "${TRANSITION_PROBE_IP}" connect "${second_selector}" \
    >"${PRIVATE_ROOT}/lost-response-connect.stdout" 2>"${PRIVATE_ROOT}/lost-response-connect.stderr"
  failed_rc=$?
  set -e
  (( failed_rc != 0 && failed_rc != 125 )) || return 1
  assert_transition_counters blocked
  ! grep -Fx 'Connected' "${PRIVATE_ROOT}/lost-response-connect.stdout" >/dev/null || return 1
  grep -F 'daemon lifecycle outcome unknown' "${PRIVATE_ROOT}/lost-response-connect.stderr" >/dev/null || return 1
  wait "${TRANSITION_PROXY_PID}" || return 1
  TRANSITION_PROXY_PID=""
  guest_exec test -f "${marker}" || return 1
  assert_transition_verified_active "${second_id}" "${session_id}" "${table_id}" "${SECOND_ENDPOINT_IP}"
  active_tx="$(guest_exec jq -er '.active_transaction_id' "${GUEST_PRIVATE}/status.json")"
  [[ -n "${active_tx}" ]] || return 1

  # The next command observes the committed B generation, then replaces it
  # with A. It must not replay the lost B mutation or publish a false A no-op.
  run_protected_transition "${first_selector}" >"${PRIVATE_ROOT}/after-lost-response.stdout" \
    2>"${PRIVATE_ROOT}/after-lost-response.stderr"
  assert_transition_counters blocked
  record_evidence transition.lost_response_committed pass
}

assert_transition_traffic() {
  guest_exec resolvectl flush-caches
  guest_exec timeout 20 getent ahostsv4 example.com >/dev/null
  guest_exec timeout 30 curl -4 -fsS -o /dev/null https://example.com/
}

assert_transition_counters() {
  local counters
  counters="$(sudo -n nft -j list chain "${NFT_FAMILY}" "${NFT_TABLE}" transition |
    jq -ce '[.nftables[] | .rule.expr[]? | .counter.packets? // empty]')" || return 1
  case "$1" in
    blocked) [[ "${counters}" == '[0,0,0]' ]] ;;
    control) jq -e 'length == 3 and all(.[]; type == "number" and . > 0)' <<<"${counters}" >/dev/null ;;
    *) return 1 ;;
  esac
}

run_protected_transition() {
  run_guest_user python3 "${TRANSITION_PROBE}" "${GUEST_IF}" "${TRANSITION_PROBE_IP}" connect "$@"
}

assert_rejected_profile() {
  local selector="$1" restore="$2" cursor previous rc=0
  cursor="$(guest_exec journalctl -u podlazd.service -n 1 --no-pager -o json | jq -er '.__CURSOR')"
  previous="$(guest_exec jq -er '.generated_at' /run/podlaz/diagnostics/tun-last.json)"
  [[ -n "${cursor}" && -n "${previous}" ]] || return 1
  if [[ "${restore}" == completed ]]; then
    run_protected_transition "${selector}" >"${PRIVATE_ROOT}/rejected-${restore}.stdout" 2>"${PRIVATE_ROOT}/rejected-${restore}.stderr" || rc=$?
    assert_transition_counters blocked
  else
    run_guest_user /usr/bin/podlaz connect "${selector}" >"${PRIVATE_ROOT}/rejected-${restore}.stdout" 2>"${PRIVATE_ROOT}/rejected-${restore}.stderr" || rc=$?
  fi
  (( rc != 0 && rc != 125 )) || return 1
  ! grep -Fx 'Connected' "${PRIVATE_ROOT}/rejected-${restore}.stdout" >/dev/null || return 1
  grep -F 'rolled back' "${PRIVATE_ROOT}/rejected-${restore}.stderr" >/dev/null
  guest_exec journalctl --sync
  guest_exec python3 /workspace/scripts/e2e/lib/tun_connect_failure.py "${cursor}" "${previous}" "${restore}"
}

qualify_scoped_dns_rollback() {
  local selector="$1" profile="$2" resolver_pid resolver_uid
  # Keep the daemon's TCP/53 probe intact. Only suppress DNS sockets
  # belonging to the guest resolver on the TUN of the previously healthy B.
  mark_failure fixture transition.dns_fault
  resolver_pid="$(guest_exec systemctl show -p MainPID --value systemd-resolved.service)"
  [[ "${resolver_pid}" =~ ^[1-9][0-9]*$ ]] || return 1
  resolver_uid="$(guest_exec cat "/proc/${resolver_pid}/status" | awk '/^Uid:/ {print $3}')"
  [[ "${resolver_uid}" =~ ^[1-9][0-9]*$ && "${resolver_uid}" == "$(guest_exec id -u systemd-resolve)" ]] || return 1
  guest_exec nft create table ip pzsynt_dns_fault
  guest_exec nft 'add chain ip pzsynt_dns_fault output { type filter hook output priority 10; }'
  guest_exec nft "add rule ip pzsynt_dns_fault output oifname \"podlaz0\" meta skuid ${resolver_uid} meta l4proto { tcp, udp } th dport 53 counter drop"
  mark_failure product transition.scoped_dns_rollback
  assert_rejected_profile "${selector}" none
  guest_exec jq -e '
    .failure_phase == "resolved-link-query-verify" and
    any(.probes[]; .id == "lifecycle-failure-connectivity-verify" and .status == "fail" and
        .duration_ms > 0 and (.failure_phase == "command-timeout" or .failure_phase == "command-failure"))
  ' /run/podlaz/diagnostics/tun-last.json >/dev/null
  guest_exec nft -j list chain ip pzsynt_dns_fault output |
    jq -e '[.nftables[] | .rule.expr[]? | .counter.packets? // empty] | length == 1 and .[0] > 0' >/dev/null
  guest_exec nft delete table ip pzsynt_dns_fault
  wait_guest_status failed-connect-inactive 80
  assert_terminal_authority_clean
  assert_guest_network_baseline_restored

  # The first command after cleanup must work on the identical profile.
  run_guest_user /usr/bin/podlaz connect "${selector}" >"${PRIVATE_ROOT}/retry-b.stdout" 2>"${PRIVATE_ROOT}/retry-b.stderr"
  wait_guest_status verified-active 150
  [[ "$(guest_exec jq -er '.profile_id' "${GUEST_PRIVATE}/status.json")" == "${profile}" ]] || return 1
  assert_verified_active_authority
  assert_transition_traffic
  run_guest_user /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/after-retry-b.stdout"
  wait_guest_status clean-inactive 80
  assert_terminal_authority_clean
  assert_guest_network_baseline_restored
  record_evidence transition.scoped_dns_rollback pass
}

qualify_resolver_restart() {
  local profile="$1" session="$2" table="$3"
  mark_failure fixture transition.resolver_restart
  # Hold the replacement service before it acquires its bus name. A verified
  # sample from before this guest-only fault cannot qualify recovery.
  guest_exec /bin/bash -euo pipefail <<'RESOLVER'
unit=systemd-resolved.service
dropin=/run/systemd/system/systemd-resolved.service.d/99-podlaz-qualification.conf
hold=/run/podlaz-resolver-hold
before="$(systemctl show -p InvocationID --value "${unit}")"
[[ -n "${before}" ]]
install -d -m 0755 "$(dirname "${dropin}")"
trap 'rm -f -- "${hold}" "${dropin}"; systemctl daemon-reload' EXIT
touch "${hold}"
cat >"${dropin}" <<'CONF'
[Service]
ExecStartPre=/usr/bin/timeout 45 /bin/sh -c 'while test -e /run/podlaz-resolver-hold; do sleep 0.1; done'
CONF
systemctl daemon-reload
systemctl restart --no-block "${unit}"
timeout 20 /bin/bash -ec 'until [[ "$(systemctl show -p SubState --value systemd-resolved.service)" == start-pre ]]; do sleep 0.1; done'
# The daemon must withdraw verified health while the resolver is down,
# retaining the active TUN and its protection.
observed=false
for attempt in $(seq 1 50); do
  if curl -fsS --max-time 3 --unix-socket /run/podlaz/podlazd.sock http://localhost/v1/status |
      jq -e '.connection == "active" and .mode == "tun" and (.tun_health.state == "revalidating" or .tun_health.state == "degraded")' >/dev/null; then
    observed=true
    break
  fi
  sleep 0.1
done
[[ "${observed}" == true && "$(systemctl show -p SubState --value "${unit}")" == start-pre ]]
rm -f -- "${hold}"
timeout 30 /bin/bash -ec 'until systemctl is-active --quiet systemd-resolved.service; do sleep 0.1; done'
after="$(systemctl show -p InvocationID --value "${unit}")"
[[ -n "${after}" && "${after}" != "${before}" ]]
RESOLVER
  mark_failure product transition.resolver_restarted
  assert_transition_verified_active "${profile}" "${session}" "${table}"
  guest_exec timeout 20 resolvectl --cache=no --interface=podlaz0 -4 query example.com >/dev/null
  assert_transition_traffic
  record_evidence transition.resolver_restarted pass
}

qualify_profile_transitions() {
  [[ "${PODLAZ_E2E_PROFILE_TRANSITIONS}" == true ]] || return 0
  [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == vless && "${PODLAZ_E2E_GUEST_SUITE}" == noble ]] || return 1

  local first_selector second_selector rejected_selector rejected_b_selector first_id second_id
  local session_id table_id tx_a tx_b tx_stable first_hash current_hash first_pid second_pid

  first_selector="$(guest_exec cat "${GUEST_PRIVATE}/profile-selector")"
  first_id="$(guest_exec jq -er '.profile_id' "${GUEST_PRIVATE}/status.json")"
  tx_a="$(guest_exec jq -er '.active_transaction_id' "${GUEST_PRIVATE}/status.json")"
  session_id="$(guest_exec jq -er '.session_id' /run/podlaz/network-session-continuation.json)"
  table_id="$(guest_exec jq -er '.protection.table' /run/podlaz/network-session-continuation.json)"
  first_hash="$(guest_exec sha256sum /run/podlaz/network-session-continuation.json | awk '{print $1}')"

  mark_failure product transition.import_profiles
  local name
  for name in second rejected rejected-b; do
    guest_exec install -o e2e -g e2e -m 0600 "/run/podlaz-synthetic-xray/${name}-client-uri" "${GUEST_PRIVATE}/${name}-client-uri"
    run_guest_user /usr/bin/podlaz import "${GUEST_PRIVATE}/${name}-client-uri" >"${PRIVATE_ROOT}/${name}-import.stdout" 2>"${PRIVATE_ROOT}/${name}-import.stderr"
  done
  second_selector="$(sed -n 's/^Profile: //p' "${PRIVATE_ROOT}/second-import.stdout" | head -n1)"
  rejected_selector="$(sed -n 's/^Profile: //p' "${PRIVATE_ROOT}/rejected-import.stdout" | head -n1)"
  rejected_b_selector="$(sed -n 's/^Profile: //p' "${PRIVATE_ROOT}/rejected-b-import.stdout" | head -n1)"
  [[ -n "${first_selector}" && -n "${second_selector}" && -n "${rejected_selector}" && -n "${rejected_b_selector}" ]] || return 1
  [[ "${rejected_selector}" != "${rejected_b_selector}" ]] || return 1
  run_guest_user /usr/bin/podlaz profile list >"${PRIVATE_ROOT}/profile-list.stdout" 2>"${PRIVATE_ROOT}/profile-list.stderr"
  second_id="$(run_guest_user /usr/bin/podlaz profile show "${second_selector}" | sed -n 's/^ID: //p')"
  [[ -n "${second_id}" && "${second_id}" != "${first_id}" ]] || return 1
  record_evidence transition.second_profile pass

  mark_failure product transition.repeated_connect
  run_guest_user /usr/bin/podlaz connect "${first_selector}" >"${PRIVATE_ROOT}/repeated-connect.stdout" 2>"${PRIVATE_ROOT}/repeated-connect.stderr"
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"
  tx_stable="$(guest_exec jq -er '.active_transaction_id' "${GUEST_PRIVATE}/status.json")"
  current_hash="$(guest_exec sha256sum /run/podlaz/network-session-continuation.json | awk '{print $1}')"
  [[ "${tx_stable}" == "${tx_a}" && "${current_hash}" == "${first_hash}" ]] || return 1
  record_evidence transition.repeated_connect pass

  mark_failure product transition.concurrent_connects
  run_guest_user /usr/bin/podlaz connect "${first_selector}" >"${PRIVATE_ROOT}/parallel-1.stdout" 2>"${PRIVATE_ROOT}/parallel-1.stderr" &
  first_pid=$!
  run_guest_user /usr/bin/podlaz connect "${first_selector}" >"${PRIVATE_ROOT}/parallel-2.stdout" 2>"${PRIVATE_ROOT}/parallel-2.stderr" &
  second_pid=$!
  wait "${first_pid}"
  wait "${second_pid}"
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"
  [[ "$(guest_exec jq -er '.active_transaction_id' "${GUEST_PRIVATE}/status.json")" == "${tx_a}" ]] || return 1
  record_evidence transition.concurrent_connects pass

  mark_failure product transition.a_to_b
  run_protected_transition "${second_selector}" >"${PRIVATE_ROOT}/a-to-b.stdout" 2>"${PRIVATE_ROOT}/a-to-b.stderr"
  assert_transition_counters blocked
  wait_guest_status verified-active 150
  tx_b="$(guest_exec jq -er '.active_transaction_id' "${GUEST_PRIVATE}/status.json")"
  [[ "${second_id}" != "${first_id}" && "${tx_b}" != "${tx_a}" ]] || return 1
  assert_transition_verified_active "${second_id}" "${session_id}" "${table_id}" "${SECOND_ENDPOINT_IP}"
  assert_transition_traffic
  record_evidence transition.a_to_b pass

  mark_failure product transition.b_to_a
  # Unqualified connect must still use the user's originally selected A.
  run_protected_transition >"${PRIVATE_ROOT}/b-to-a.stdout" 2>"${PRIVATE_ROOT}/b-to-a.stderr"
  assert_transition_counters blocked
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"
  [[ "$(guest_exec jq -er '.active_transaction_id' "${GUEST_PRIVATE}/status.json")" != "${tx_b}" ]] || return 1
  assert_transition_traffic
  record_evidence transition.b_to_a pass
  record_evidence transition.selection_preserved pass

  mark_failure product transition.failed_switch_restored
  # A distinct valid VLESS profile with an unrecognized identity must fail
  # connectivity verification, then reconnect A behind the retained envelope.
  assert_rejected_profile "${rejected_selector}" completed
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"
  assert_transition_traffic
  record_evidence transition.failed_switch_restored pass

  mark_failure product transition.distinct_failure_restored
  assert_rejected_profile "${rejected_b_selector}" completed
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"
  assert_transition_traffic
  record_evidence transition.distinct_failure_restored pass

  qualify_lost_lifecycle_response "${first_selector}" "${second_selector}" "${second_id}" "${session_id}" "${table_id}"
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"

  mark_failure product transition.restart_restored
  guest_exec systemctl restart podlazd.service
  assert_transition_verified_active "${first_id}" "${session_id}" "${table_id}"
  record_evidence transition.restart_restored pass
  qualify_resolver_restart "${first_id}" "${session_id}" "${table_id}"

  mark_failure product transition.direct_egress_blocked
  assert_transition_counters blocked
  run_guest_user /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/before-fresh-failure.stdout"
  wait_guest_status clean-inactive 80
  assert_terminal_authority_clean
  mark_failure fixture transition.direct_egress_control
  run_guest_user python3 "${TRANSITION_PROBE}" "${GUEST_IF}" "${TRANSITION_PROBE_IP}" control
  assert_transition_counters control
  record_evidence transition.direct_egress_blocked pass

  qualify_scoped_dns_rollback "${second_selector}" "${second_id}"

  mark_failure product transition.fresh_failure_reconnected
  assert_rejected_profile "${rejected_b_selector}" none
  wait_guest_status failed-connect-inactive 80
  assert_terminal_authority_clean
  assert_guest_network_baseline_restored
  # The failed one-shot selection must leave A selected and immediately usable.
  run_guest_user /usr/bin/podlaz connect >"${PRIVATE_ROOT}/after-fresh-failure.stdout" 2>"${PRIVATE_ROOT}/after-fresh-failure.stderr"
  wait_guest_status verified-active 150
  [[ "$(guest_exec jq -er '.profile_id' "${GUEST_PRIVATE}/status.json")" == "${first_id}" ]] || return 1
  assert_verified_active_authority
  assert_transition_traffic
  record_evidence transition.fresh_failure_reconnected pass
}

qualify_systemd259_active_resolved() {
  [[ "${PODLAZ_E2E_GUEST_SUITE}" == resolute ]] || return 0

  guest_exec /bin/bash -lc "systemctl --version | head -n1 | grep -E '^systemd 259( |$)' >/dev/null"
  record_evidence resolved.systemd259 pass

  guest_exec /bin/bash -lc "resolvectl status podlaz0 --no-pager >'${GUEST_PRIVATE}/resolved-status.txt'"
  guest_exec grep -Eq '^[[:space:]]*Default Route:[[:space:]]+yes[[:space:]]*$' "${GUEST_PRIVATE}/resolved-status.txt"
  record_evidence resolved.default_route_field pass

  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/systemd259-status-1.stdout" 2>"${PRIVATE_ROOT}/systemd259-status-1.stderr"
  grep -Fx 'Status: Connected' "${PRIVATE_ROOT}/systemd259-status-1.stdout" >/dev/null
  grep -Fx 'Protection: Active' "${PRIVATE_ROOT}/systemd259-status-1.stdout" >/dev/null
  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/systemd259-status-2.stdout" 2>"${PRIVATE_ROOT}/systemd259-status-2.stderr"
  grep -Fx 'Status: Connected' "${PRIVATE_ROOT}/systemd259-status-2.stdout" >/dev/null
  grep -Fx 'Protection: Active' "${PRIVATE_ROOT}/systemd259-status-2.stdout" >/dev/null
  record_evidence resolved.active_status pass

  run_guest_user /usr/bin/podlaz debug recover --json >"${PRIVATE_ROOT}/systemd259-active-recover.json" 2>"${PRIVATE_ROOT}/systemd259-active-recover.stderr"
  (
    source "${SCRIPT_DIR}/lib/recovery_json.sh"
    assert_clean_recovery_json_file "${PRIVATE_ROOT}/systemd259-active-recover.json"
  )
  record_evidence resolved.active_recovery pass
}

qualify_systemd259_inactive_resolved() {
  [[ "${PODLAZ_E2E_GUEST_SUITE}" == resolute ]] || return 0

  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/systemd259-inactive-status.stdout" 2>"${PRIVATE_ROOT}/systemd259-inactive-status.stderr"
  grep -Fx 'Status: Disconnected' "${PRIVATE_ROOT}/systemd259-inactive-status.stdout" >/dev/null
  record_evidence resolved.inactive_status pass
}

qualify_systemd259_reconnect() {
  [[ "${PODLAZ_E2E_GUEST_SUITE}" == resolute ]] || return 0

  run_guest_user /usr/bin/podlaz connect >"${PRIVATE_ROOT}/systemd259-reconnect.stdout" 2>"${PRIVATE_ROOT}/systemd259-reconnect.stderr"
  wait_guest_status verified-active 120
  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/systemd259-reconnect-status.stdout" 2>"${PRIVATE_ROOT}/systemd259-reconnect-status.stderr"
  grep -Fx 'Status: Connected' "${PRIVATE_ROOT}/systemd259-reconnect-status.stdout" >/dev/null
  grep -Fx 'Protection: Active' "${PRIVATE_ROOT}/systemd259-reconnect-status.stdout" >/dev/null
  guest_exec /bin/bash -lc "resolvectl status podlaz0 --no-pager | grep -Eq '^[[:space:]]*Default Route:[[:space:]]+yes[[:space:]]*$'"
  run_guest_user /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/systemd259-final-disconnect.stdout" 2>"${PRIVATE_ROOT}/systemd259-final-disconnect.stderr"
  wait_guest_status clean-inactive 80
  assert_terminal_authority_clean
  assert_guest_network_baseline_restored
  record_evidence resolved.reconnect pass
}

assert_terminal_authority_clean() {
  guest_exec /bin/bash -lc "cd /workspace && source scripts/e2e/lib/e2e.sh && source scripts/e2e/lib/tun_package_assertions.sh && verify_tun_package_resources_absent terminal '${HOSTED_NETWORK_AUTHORITY_HELPER}' '${GUEST_MANIFEST}'"
  guest_exec test ! -e /run/podlaz/network-session-continuation.json
  if guest_exec /bin/bash -lc "nft list tables | grep -E 'table inet podlaz_pe_[0-9a-f]+'" >/dev/null 2>&1; then
    return 1
  fi
  if guest_exec nmcli -t -f NAME,DEVICE connection show --active | grep -F ':podlaz0' >/dev/null; then
    return 1
  fi
  guest_exec nmcli -t -f NAME,DEVICE connection show --active | grep -Fx "synthetic-uplink:${GUEST_IF}" >/dev/null
  # Expansion is intentionally evaluated by guest bash.
  # shellcheck disable=SC2016
  guest_exec /bin/bash -lc 'daemon="$(systemctl show -p MainPID --value podlazd.service)"; for pid in $(pgrep -P "$daemon" 2>/dev/null || true); do [[ "$(readlink -f "/proc/${pid}/exe" 2>/dev/null || true)" != /usr/lib/podlaz/xray ]] || exit 1; done'
  assert_foreign_sentinel
}

run_clean_recovery() {
  guest_exec /bin/bash -lc "runuser -u e2e -- env XDG_CONFIG_HOME='${GUEST_XDG}/config' XDG_STATE_HOME='${GUEST_XDG}/state' XDG_CACHE_HOME='${GUEST_XDG}/cache' /usr/bin/podlaz debug recover --json >'${GUEST_PRIVATE}/recover.json' 2>'${GUEST_PRIVATE}/recover.stderr'"
  guest_exec /bin/bash -lc "cd /workspace && source scripts/e2e/lib/e2e.sh && source scripts/e2e/lib/recovery_json.sh && assert_clean_recovery_json_file '${GUEST_PRIVATE}/recover.json'"
}

assert_direct_https_control() {
  guest_exec timeout 15 curl -4 -fsS --interface "${GUEST_IF}" \
    --resolve "example.com:443:$1" -o /dev/null https://example.com/
}

prepare_offline_disconnect_qualification() {
  local override=/run/systemd/system/podlazd.service.d/99-offline-disconnect.conf
  guest_exec install -d -m 0755 /run/systemd/system/podlazd.service.d
  guest_exec tee "${override}" >/dev/null <<'EOF_OVERRIDE'
[Service]
Environment=PODLAZ_E2E_PRIVACY_TEARDOWN_PAUSE=true
Environment=PODLAZ_E2E_PRIVACY_TEARDOWN_PAUSE_DIR=/run/podlaz/offline-disconnect
Environment=PODLAZ_E2E_PRIVACY_PROTECTION_CLEAN_PAUSE=true
EOF_OVERRIDE
  guest_exec systemctl daemon-reload
  guest_exec systemctl restart podlazd.service
  wait_guest_status verified-active 120
  assert_verified_active_authority
  run_guest_user /usr/bin/podlaz autostart enable >"${PRIVATE_ROOT}/autostart-enable.stdout"
}

wait_offline_disconnect_boundary() {
  local marker="$1" disconnect_pid="$2" attempt
  for attempt in $(seq 1 100); do
    guest_exec test -f "${marker}" >/dev/null 2>&1 && return 0
    kill -0 "${disconnect_pid}" 2>/dev/null || return 1
    sleep 0.2
  done
  return 1
}

qualify_disconnect_with_unavailable_network() {
  local mode run control_ip default_route expected_warning disconnect_pid daemon_pid replacement_pid
  local hook_dir=/run/podlaz/offline-disconnect
  local session=/run/podlaz/network-session-continuation.json
  local -a route_args
  control_ip="$(guest_exec getent ahostsv4 example.com | awk 'NR == 1 { print $1 }')"
  [[ -n "${control_ip}" ]]
  default_route="$(guest_exec ip -4 route show default dev "${GUEST_IF}")"
  [[ -n "${default_route}" && "${default_route}" != *$'\n'* ]]
  read -r -a route_args <<<"${default_route}"

  for mode in probe_target_unreachable no_default_route; do
    for run in disconnect restart; do
      mark_failure product "disconnect.${mode}.${run}.boundary"
      guest_exec rm -f "${hook_dir}"/terminal-{data-plane,protection}-clean.{ready,continue}
      run_guest_user timeout 50 /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/${mode}-${run}.stdout" 2>"${PRIVATE_ROOT}/${mode}-${run}.stderr" &
      disconnect_pid=$!
      wait_offline_disconnect_boundary "${hook_dir}/terminal-data-plane-clean.ready" "${disconnect_pid}"
      guest_exec touch "${hook_dir}/terminal-data-plane-clean.continue"
      wait_offline_disconnect_boundary "${hook_dir}/terminal-protection-clean.ready" "${disconnect_pid}"
      guest_exec jq -e '.intent == "disconnect" and .protection == null' "${session}" >/dev/null
      guest_exec /bin/bash -lc "cd /workspace && source scripts/e2e/lib/e2e.sh && source scripts/e2e/lib/tun_package_assertions.sh && verify_tun_package_resources_absent post-cleanup '${HOSTED_NETWORK_AUTHORITY_HELPER}' '${GUEST_MANIFEST}'"
      assert_foreign_sentinel

      mark_failure fixture "disconnect.${mode}.${run}.inject"
      if [[ "${mode}" == probe_target_unreachable ]]; then
        guest_exec nft add table ip pzsynt_probe_fault
        guest_exec nft 'add chain ip pzsynt_probe_fault output { type filter hook output priority 10; }'
        guest_exec nft add rule ip pzsynt_probe_fault output oifname "${GUEST_IF}" \
          ip daddr 1.1.1.1 tcp dport 53 reject with icmp type host-unreachable
        expected_warning='verify remaining host TCP connectivity: .*no route to host'
        assert_direct_https_control "${control_ip}"
      else
        guest_exec ip -4 route del "${route_args[@]}"
        [[ -z "$(guest_exec ip -4 route show default)" ]]
        expected_warning='remaining host default IPv4 route is missing'
        if assert_direct_https_control "${control_ip}" >"${PRIVATE_ROOT}/offline-control.log" 2>&1; then
          fail "independent direct HTTPS unexpectedly succeeded without a default route"
        fi
      fi

      mark_failure product "disconnect.${mode}.${run}"
      if [[ "${run}" == disconnect ]]; then
        guest_exec touch "${hook_dir}/terminal-protection-clean.continue"
        wait "${disconnect_pid}"
        grep -Fx 'Disconnected' "${PRIVATE_ROOT}/${mode}-${run}.stdout" >/dev/null
        grep -E "^Warning: Ordinary network check failed after [^:]+: ${expected_warning}" "${PRIVATE_ROOT}/${mode}-${run}.stdout" >/dev/null
        record_evidence "disconnect.${mode}" pass
      else
        daemon_pid="$(guest_exec systemctl show -p MainPID --value podlazd.service)"
        [[ "${daemon_pid}" =~ ^[1-9][0-9]*$ ]]
        guest_exec systemctl kill --kill-whom=main --signal=KILL podlazd.service
        if wait "${disconnect_pid}"; then
          fail "disconnect unexpectedly returned success before the interrupted teardown was finalized"
        fi
        guest_exec systemctl reset-failed podlazd.service
        guest_exec systemctl start podlazd.service
        wait_guest_status clean-inactive 80
        replacement_pid="$(guest_exec systemctl show -p MainPID --value podlazd.service)"
        [[ "${replacement_pid}" =~ ^[1-9][0-9]*$ && "${replacement_pid}" != "${daemon_pid}" ]]
        guest_exec journalctl -u podlazd.service "_PID=${replacement_pid}" --no-pager >"${PRIVATE_ROOT}/${mode}-restart.log"
        grep -E "Ordinary network check failed after [^:]+: ${expected_warning}" "${PRIVATE_ROOT}/${mode}-restart.log" >/dev/null
      fi
      wait_guest_status clean-inactive 80
      assert_terminal_authority_clean
      run_guest_user /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/repeat-${mode}.stdout"
      grep -Fx 'Disconnected' "${PRIVATE_ROOT}/repeat-${mode}.stdout" >/dev/null
      run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/status-${mode}.stdout"
      grep -Fx 'Status: Disconnected' "${PRIVATE_ROOT}/status-${mode}.stdout" >/dev/null
      grep -Fx 'Autostart: Enabled for next boot' "${PRIVATE_ROOT}/status-${mode}.stdout" >/dev/null
      run_clean_recovery

      mark_failure fixture "disconnect.${mode}.${run}.restore"
      if [[ "${mode}" == probe_target_unreachable ]]; then
        guest_exec nft delete table ip pzsynt_probe_fault
      else
        guest_exec ip -4 route replace "${route_args[@]}"
      fi
      assert_direct_https_control "${control_ip}"
      assert_guest_network_baseline_restored

      mark_failure product "disconnect.${mode}.${run}.reconnect"
      run_guest_user /usr/bin/podlaz connect >"${PRIVATE_ROOT}/reconnect-${mode}.stdout" 2>"${PRIVATE_ROOT}/reconnect-${mode}.stderr"
      wait_guest_status verified-active 120
      assert_verified_active_authority
    done
  done

  guest_exec rm -f /run/systemd/system/podlazd.service.d/99-offline-disconnect.conf
  guest_exec systemctl daemon-reload
  guest_exec touch "${hook_dir}/terminal-protection-clean.continue"
  record_evidence disconnect.restart_and_repeat pass
  record_evidence disconnect.reconnect_after_uplink_restore pass
}

run_scenario() {
  local import_code connect_code
  mark_failure infrastructure outer.baseline
  capture_outer_baseline
  mark_failure infrastructure guest.prepare
  prepare_system_guest
  start_system_guest
  hosted_control_pause guest-ready
  mark_failure product candidate.provenance
  install_candidate_in_guest
  assert_guest_package_provenance
  record_evidence candidate.provenance pass

  guest_exec install -d -o e2e -g e2e -m 0700 "${GUEST_XDG}" "${GUEST_XDG}/config" "${GUEST_XDG}/state" "${GUEST_XDG}/cache" "${GUEST_PRIVATE}"
  mark_failure fixture synthetic.endpoint
  start_synthetic_xray_endpoint
  install_tun_authorization

  mark_failure diagnostic_unknown profile.import
  set +e
  if [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == hysteria2 ]]; then
    guest_exec /bin/bash -lc "install -o e2e -g e2e -m 0600 /run/podlaz-synthetic-xray/client.yaml '${GUEST_XDG}/client.yaml' && runuser -u e2e -- env XDG_CONFIG_HOME='${GUEST_XDG}/config' XDG_STATE_HOME='${GUEST_XDG}/state' XDG_CACHE_HOME='${GUEST_XDG}/cache' /usr/bin/podlaz import '${GUEST_XDG}/client.yaml' >${GUEST_PRIVATE}/import.stdout 2>${GUEST_PRIVATE}/import.stderr"
  else
    guest_exec /bin/bash -lc "URI=\$(cat /run/podlaz-synthetic-xray/client-uri); runuser -u e2e -- env XDG_CONFIG_HOME='${GUEST_XDG}/config' XDG_STATE_HOME='${GUEST_XDG}/state' XDG_CACHE_HOME='${GUEST_XDG}/cache' /usr/bin/podlaz import \"\${URI}\" >${GUEST_PRIVATE}/import.stdout 2>${GUEST_PRIVATE}/import.stderr"
  fi
  import_code=$?
  set -e
  (( import_code == 0 )) || return 1
  guest_exec /bin/bash -lc "sed -n 's/^Profile: //p' ${GUEST_PRIVATE}/import.stdout | head -n1 >${GUEST_PRIVATE}/profile-selector && test -s ${GUEST_PRIVATE}/profile-selector"

  mark_failure product ordinary_user.boundary
  assert_ordinary_user_boundary
  record_evidence ordinary_user.boundary pass
  create_foreign_sentinel
  capture_guest_network_baseline
  qualify_explicit_proxy_only
  hosted_control_pause candidate-ready

  mark_failure diagnostic_unknown tun.connect
  set +e
  guest_exec /bin/bash -lc "runuser -u e2e -- env XDG_CONFIG_HOME='${GUEST_XDG}/config' XDG_STATE_HOME='${GUEST_XDG}/state' XDG_CACHE_HOME='${GUEST_XDG}/cache' /usr/bin/podlaz connect >${GUEST_PRIVATE}/connect.stdout 2>${GUEST_PRIVATE}/connect.stderr"
  connect_code=$?
  set -e
  if (( connect_code != 0 )) && [[ "${HOSTED_EXPECT_CONNECT_FAILURE}" == true ]]; then
    hosted_control_pause connect-failed
  fi
  if (( connect_code != 0 )) && [[ "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" == hysteria2 ]]; then
    # Only static diagnostic labels enter CI logs. Private command output stays
    # inside disposable guest and is never uploaded or echoed.
    for signature in "certificate signed by unknown authority" "certificate verify" "TLS handshake" "authentication failed" "invalid argument" "connection refused" "context deadline exceeded" "timeout" "operation not permitted" "failed to create server" "failed to initialize" "failed to verify" "unable to connect" "failed to detect" "failed to retrieve"; do
      if guest_exec grep -qiF -- "${signature}" "${GUEST_PRIVATE}/connect.stderr" >/dev/null 2>&1; then
        printf 'hysteria-connect-class=%s\\n' "${signature// /_}"
      fi
    done
    for signature in "could not verify DNS" "could not verify full-VPN" "could not verify the VPN connection" "TUN mode requires" "no network changes" "rolled back" "daemon did not publish" "unable to connect" "connection failed" "profile cannot" "invalid profile"; do
      if guest_exec grep -qiF -- "${signature}" "${GUEST_PRIVATE}/connect.stderr" >/dev/null 2>&1; then
        printf 'hysteria-phase=%s\\n' "${signature// /_}"
      fi
    done
    for signature in "authentication failed" "tls: bad certificate" "certificate signed by unknown authority" "handshake" "timeout" "failed to accept" "failed to create server" "invalid argument"; do
      if grep -qiF -- "${signature}" "${XRAY_ROOT}/server.log"; then
        printf 'hysteria-endpoint-class=%s\\n' "${signature// /_}"
      fi
    done
    if grep -qiF 'failed to start' "${XRAY_ROOT}/server.log"; then
      printf 'hysteria-server-class=start_failed\\n'
    fi
  fi
  (( connect_code == 0 )) || return "${connect_code}"
  wait_guest_status verified-active 120
  mark_failure diagnostic_unknown tun.authority
  assert_verified_active_authority
  # Exercise the actual installed CLI product status through the same strict
  # classifier used by the resource-soak precondition, without starting a soak.
  run_guest_user /usr/bin/podlaz status >"${PRIVATE_ROOT}/tun-status.stdout" 2>"${PRIVATE_ROOT}/tun-status.stderr"
  python3 "${REPO_ROOT}/scripts/e2e/lib/tun_soak_status.py" classify \
    --stdout-file "${PRIVATE_ROOT}/tun-status.stdout" --exit-code 0 | grep -Fxq 'verified'
  record_evidence tun.verified_active pass
  qualify_systemd259_active_resolved
  hosted_control_pause verified-active

  if [[ "${HOSTED_EXPECT_EXTERNAL_TERMINAL}" == true ]]; then
    mark_failure product tun.external_terminal
    wait_guest_status terminal-inactive 80
  else
    mark_failure diagnostic_unknown tun.active_traffic
    run_active_traffic_checks
    mark_failure diagnostic_unknown tun.doctor
    run_tun_doctor

    qualify_profile_transitions
    if [[ "${HOSTED_OFFLINE_DISCONNECT}" == true ]]; then
      prepare_offline_disconnect_qualification
      qualify_disconnect_with_unavailable_network
    fi

    mark_failure diagnostic_unknown tun.disconnect
    run_guest_user /usr/bin/podlaz disconnect >"${PRIVATE_ROOT}/disconnect.stdout" 2>"${PRIVATE_ROOT}/disconnect.stderr"
    wait_guest_status clean-inactive 80
    qualify_systemd259_inactive_resolved
    record_evidence tun.clean_disconnect pass
  fi

  mark_failure diagnostic_unknown tun.terminal_cleanup
  assert_terminal_authority_clean
  record_evidence tun.terminal_cleanup pass
  hosted_control_pause terminal-clean
  assert_guest_network_baseline_restored
  record_evidence guest.baseline_restored pass
  mark_failure diagnostic_unknown guest.connectivity_restored
  guest_exec resolvectl flush-caches
  guest_exec timeout 20 getent ahostsv4 example.com >/dev/null
  guest_exec timeout 30 curl -4 -fsS -o /dev/null https://example.com/

  mark_failure diagnostic_unknown tun.recovery
  run_clean_recovery
  record_evidence tun.recovery_clean pass
  qualify_systemd259_reconnect
  FAILURE_CLASS=none
  FAILURE_STEP=none
}

main() {
  (($# == 1)) || fail "usage: $0 CANDIDATE.deb"
  require_cmd openssl awk bash chmod cmp curl debootstrap dpkg dpkg-deb find grep install ip iptables jq mktemp nft python3 readlink rm seq sha256sum sleep ss sudo systemd-nspawn systemd-run timeout
  validate_candidate "$1"
  case "${PODLAZ_E2E_SYNTHETIC_PROTOCOL}" in
    vless|vmess|trojan|shadowsocks|hysteria2) ;;
    *) fail "unsupported synthetic endpoint protocol" ;;
  esac
  case "${HOSTED_EXPECT_CONNECT_FAILURE}:${HOSTED_EXPECT_EXTERNAL_TERMINAL}" in
    false:false|true:false|false:true) ;;
    *) fail "hosted failure mode flags are invalid or conflicting" ;;
  esac
  case "${HOSTED_OFFLINE_DISCONNECT}:${HOSTED_EXPECT_EXTERNAL_TERMINAL}:${HOSTED_EXPECT_CONNECT_FAILURE}" in
    false:*|true:false:false) ;;
    *) fail "offline disconnect qualification flags are invalid or conflicting" ;;
  esac
  install -d -m 0700 "${PRIVATE_ROOT}" "${E2E_ARTIFACT_DIR}" "${XRAY_ROOT}"
  : >"${REPORT}"
  chmod 0600 "${REPORT}"
  trap teardown_all EXIT
  run_scenario
}

verify_packaged_vmess_transport() {
  (($# == 1)) || fail "usage: $0 verify-vmess-transport CANDIDATE.deb"
  require_cmd curl dpkg dpkg-deb mktemp openssl python3 ss timeout
  VMESS_DIRECT_ROOT="$(mktemp -d "${RUNNER_TEMP:-/tmp}/podlaz-vmess-transport.XXXXXX")"
  XRAY_ROOT="${VMESS_DIRECT_ROOT}/xray"
  ENDPOINT_IP="127.0.0.1"
  PODLAZ_E2E_SYNTHETIC_PROTOCOL=vmess
  install -d -m 0700 "${XRAY_ROOT}"
  trap 'stop_synthetic_xray_endpoint; rm -rf -- "${VMESS_DIRECT_ROOT}"' EXIT
  validate_candidate "$1"
  start_synthetic_xray_endpoint
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  if [[ "${1:-}" == verify-vmess-transport ]]; then
    shift
    verify_packaged_vmess_transport "$@"
    exit
  fi
  if [[ "${1:-}" == validate-report ]]; then
    validate_report
    exit 0
  fi

  main "$@"
fi
