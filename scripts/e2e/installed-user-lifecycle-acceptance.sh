#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/e2e.sh
source "${SCRIPT_DIR}/lib/e2e.sh"
# shellcheck source=lib/exit_trap.sh
source "${SCRIPT_DIR}/lib/exit_trap.sh"
# shellcheck source=lib/recovery_json.sh
source "${SCRIPT_DIR}/lib/recovery_json.sh"

require_cmd awk env grep id install mktemp pgrep python3 readlink ss stat sudo systemctl timeout truncate

DAEMON_SOCKET="/run/podlaz/podlazd.sock"
FIXTURE_DIR=""
EXEC_DIR=""
MODE_FILE=""
TRACE_FILE=""
DROPIN_DIR="/run/systemd/system/podlazd.service.d"
DROPIN_PATH=""
PROFILE_URI="$(vless_uri installed-user)"
PROFILE_SELECTOR=""
CONNECTED=false

run_user_podlaz() {
  local timeout_seconds="$1"
  shift
  timeout --signal=TERM --kill-after=5s "${timeout_seconds}" \
    env \
      LC_ALL=C \
      XDG_CONFIG_HOME="${XDG_CONFIG_HOME}" \
      XDG_STATE_HOME="${XDG_STATE_HOME}" \
      XDG_CACHE_HOME="${XDG_CACHE_HOME}" \
      /usr/bin/podlaz "$@"
}

set_pkcheck_mode() {
  local mode="$1"
  printf '%s\n' "${mode}" | sudo -n tee "${MODE_FILE}" >/dev/null
}

cleanup() {
  local saved=$? cleanup_failed=0
  set +e
  if [[ "${CONNECTED}" == "true" ]]; then
    set_pkcheck_mode allow >/dev/null 2>&1 || cleanup_failed=1
    run_user_podlaz 30s disconnect >/dev/null 2>&1 || cleanup_failed=1
  fi
  if [[ -n "${DROPIN_PATH}" ]]; then
    sudo -n rm -f -- "${DROPIN_PATH}" || cleanup_failed=1
    sudo -n systemctl daemon-reload || cleanup_failed=1
    sudo -n systemctl restart podlazd.service || cleanup_failed=1
  fi
  if [[ -n "${TRACE_FILE}" ]]; then
    sudo -n rm -f -- "${TRACE_FILE}" || cleanup_failed=1
  fi
  if [[ -n "${EXEC_DIR}" ]]; then
    sudo -n rm -rf -- "${EXEC_DIR}" || cleanup_failed=1
  fi
  if [[ -n "${FIXTURE_DIR}" ]]; then
    sudo -n rm -rf -- "${FIXTURE_DIR}" || cleanup_failed=1
  fi
  finish_exit_trap "${saved}" "${cleanup_failed}"
}
trap cleanup EXIT

assert_ordinary_user_socket_boundary() {
  local groups socket_metadata
  (( $(id -u) != 0 )) || fail "installed-user acceptance must not run as root"
  groups="$(id -nG)"
  if grep -qw -- podlaz <<<"${groups}"; then
    fail "installed-user acceptance must not belong to the podlaz group"
  fi

  [[ -S "${DAEMON_SOCKET}" ]] || fail "installed daemon filesystem socket is missing"
  socket_metadata="$(stat -c '%U:%G:%a' /run/podlaz/podlazd.sock)"
  [[ "${socket_metadata}" == "root:podlaz:660" ]] || \
    fail "installed daemon socket metadata is ${socket_metadata}, want root:podlaz:660"

  python3 - "${DAEMON_SOCKET}" <<'PY'
import errno
import socket
import sys

sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
try:
    sock.connect(sys.argv[1])
except OSError as exc:
    if exc.errno not in {errno.EACCES, errno.EPERM}:
        raise
else:
    raise SystemExit("filesystem socket unexpectedly reachable")
finally:
    sock.close()
PY
}

install_authorization_fixture() {
  local caller_uid
  caller_uid="$(id -u)"
  FIXTURE_DIR="$(sudo -n mktemp -d /run/podlaz-e2e-installed-user.XXXXXX)"
  MODE_FILE="${FIXTURE_DIR}/pkcheck-mode"
  set_pkcheck_mode unavailable

  # Compare the host mount with the service namespace without exposing mount data.
  sudo -n install -m 0700 /usr/bin/true "${FIXTURE_DIR}/probe"
  sudo -n python3 -I - "${FIXTURE_DIR}/probe" <<'PY'
import os
import subprocess
import sys

probe = sys.argv[1]
noexec = bool(os.statvfs(probe).f_flag & os.ST_NOEXEC)
try:
    subprocess.run([probe], check=True)
    result = "executed"
except PermissionError:
    result = "denied"
print(f"installed-user: host runtime mount noexec={noexec} probe={result}")
PY

  # Keep executable code on the packaged runtime's filesystem. Only the
  # service RuntimeDirectory is writable for evidence under ProtectSystem=strict.
  EXEC_DIR="$(sudo -n mktemp -d /usr/lib/podlaz/.e2e-pkcheck.XXXXXX)"
  TRACE_FILE="$(sudo -n mktemp /run/podlaz/.e2e-pkcheck.XXXXXX)"
  sudo -n tee "${EXEC_DIR}/pkcheck" >/dev/null <<'SH'
#!/bin/bash
set -Eeuo pipefail
mode_file="${PODLAZ_E2E_PKCHECK_MODE_FILE:?}"
# Require denial in the service even on hosts that allow execution in /run.
probe_status=0
"${mode_file%/*}/probe" 2>/dev/null || probe_status=$?
[[ "${probe_status}" == 126 ]] || exit 2
[[ $# == 5 && $1 == --action-id && $3 == --process && $5 == --allow-user-interaction ]] || exit 2
[[ $4 =~ ^[1-9][0-9]*,[1-9][0-9]*,"${PODLAZ_E2E_PKCHECK_UID:?}"$ ]] || exit 2
case "$2" in
  io.github.aidarkhusainov.podlaz.connect-proxy-only) action=connect-proxy-only ;;
  io.github.aidarkhusainov.podlaz.disconnect) action=disconnect ;;
  *) exit 2 ;;
esac
read -r mode <"${mode_file}"
case "${mode}" in
  allow) code=0 ;;
  deny) code=1 ;;
  unavailable) code=2 ;;
  *) exit 2 ;;
esac
printf '%s %s\n' "${mode}" "${action}" >>"${PODLAZ_E2E_PKCHECK_TRACE:?}"
exit "${code}"
SH
  sudo -n chmod 0700 "${EXEC_DIR}/pkcheck"
  sudo -n mkdir -p "${DROPIN_DIR}"
  DROPIN_PATH="$(sudo -n mktemp --suffix=.conf "${DROPIN_DIR}/installed-user-lifecycle-XXXXXX")"
  sudo -n tee "${DROPIN_PATH}" >/dev/null <<EOF
[Service]
NoExecPaths=${FIXTURE_DIR}
Environment=PATH=${EXEC_DIR}:/usr/sbin:/usr/bin:/sbin:/bin
Environment=PODLAZ_E2E_PKCHECK_MODE_FILE=${MODE_FILE}
Environment=PODLAZ_E2E_PKCHECK_UID=${caller_uid}
Environment=PODLAZ_E2E_PKCHECK_TRACE=${TRACE_FILE}
EOF
  sudo -n chmod 0644 "${DROPIN_PATH}"
  sudo -n systemctl daemon-reload
  sudo -n systemctl restart podlazd.service
  sudo -n systemctl is-active --quiet podlazd.service || fail "podlazd.service is not active with the authorization fixture"
}

assert_pkcheck() {
  local mode="$1" action="$2" code=0 trace error_file message class
  shift 2
  set_pkcheck_mode "${mode}"
  sudo -n truncate -s 0 "${TRACE_FILE}"
  error_file="$(mktemp "${E2E_TMP_ROOT}/installed-user.stderr.XXXXXX")"
  run_user_podlaz "$@" >/dev/null 2>"${error_file}" || code=$?
  message="$(<"${error_file}")"
  rm -f -- "${error_file}"
  if (( code == 0 )); then
    case "${action}" in
      connect-proxy-only) CONNECTED=true ;;
      disconnect) CONNECTED=false ;;
    esac
  fi

  # Only emit allowlisted classes. The CLI's raw diagnostic may contain profile data.
  case "${message}" in
    *"authorization unavailable"*) class=authorization-unavailable ;;
    *"authorization denied"*) class=denied ;;
    *"daemon lifecycle outcome unknown"*) class=unconfirmed ;;
    *"unexpected HTTP status 500"*) class=internal ;;
    "") class=none ;;
    *) class=other ;;
  esac
  trace="$(sudo -n cat "${TRACE_FILE}")"
  log "fixture authorization: mode=${mode} action=${action} cli_exit=${code} diagnostic=${class}"
  [[ "${trace}" == "${mode} ${action}" ]] || fail "expected exactly one matching pkcheck invocation under noexec"
  if [[ "${mode}" == unavailable ]]; then
    [[ "${code}" == 1 && "${class}" == authorization-unavailable ]] || fail "expected authorization unavailable with exit 1"
  else
    (( code == 0 )) || fail "authorized ordinary-user ${action} failed after fixture authorization"
  fi
}

import_profile_privately() {
  local output error_output
  mask_value "${PROFILE_URI}"
  output="$(mktemp "${E2E_TMP_ROOT}/installed-user-import.stdout.XXXXXX")"
  error_output="$(mktemp "${E2E_TMP_ROOT}/installed-user-import.stderr.XXXXXX")"
  if ! run_user_podlaz 30s import "${PROFILE_URI}" >"${output}" 2>"${error_output}"; then
    rm -f -- "${output}" "${error_output}"
    fail "ordinary-user profile import failed"
  fi
  PROFILE_SELECTOR="$(sed -n 's/^Profile: //p' "${output}" | head -n1)"
  rm -f -- "${output}" "${error_output}"
  assert_nonempty "${PROFILE_SELECTOR}" "ordinary-user imported profile selector"
  mask_value "${PROFILE_SELECTOR}"
}

assert_status_disconnected() {
  local output
  output="$(mktemp "${E2E_TMP_ROOT}/installed-user-status-disconnected.XXXXXX")"
  run_user_podlaz 20s status >"${output}" 2>&1 || fail "ordinary-user disconnected status failed"
  grep -Fx 'Status: Disconnected' "${output}" >/dev/null || fail "ordinary-user status is not disconnected"
  rm -f -- "${output}"
}

listener_present() {
  local endpoint="$1"
  ss -H -ltn | awk '{print $4}' | grep -Fx -- "${endpoint}" >/dev/null
}

wait_for_listener_state() {
  local want="$1" endpoint="$2" attempt
  for attempt in $(seq 1 50); do
    if [[ "${want}" == "present" ]] && listener_present "${endpoint}"; then
      return 0
    fi
    if [[ "${want}" == "absent" ]] && ! listener_present "${endpoint}"; then
      return 0
    fi
    sleep 0.2
  done
  fail "proxy listener ${endpoint} did not become ${want}"
}

assert_connected_proxy() {
  local output attempt code
  output="$(mktemp "${E2E_TMP_ROOT}/installed-user-status-connected.XXXXXX")"
  for attempt in $(seq 1 50); do
    set +e
    run_user_podlaz 20s status >"${output}" 2>&1
    code=$?
    set -e
    if [[ "${code}" == "0" ]] && grep -Fx 'Status: Connected' "${output}" >/dev/null && grep -Fx 'Protection: Proxy only' "${output}" >/dev/null; then
      rm -f -- "${output}"
      return 0
    fi
    sleep 0.2
  done
  rm -f -- "${output}"
  fail "ordinary-user proxy-only connection did not become connected"
}

find_packaged_xray_child() {
  local daemon_pid pid exe
  local matches=()
  daemon_pid="$(systemctl show -p MainPID --value podlazd.service)"
  [[ "${daemon_pid}" =~ ^[1-9][0-9]*$ ]] || fail "podlazd.service has no running MainPID"
  while IFS= read -r pid; do
    [[ "${pid}" =~ ^[1-9][0-9]*$ ]] || continue
    exe="$(sudo -n readlink -f "/proc/${pid}/exe" 2>/dev/null || true)"
    if [[ "${exe}" == "/usr/lib/podlaz/xray" ]]; then
      matches+=("${pid}")
    fi
  done < <(pgrep -P "${daemon_pid}" || true)
  [[ "${#matches[@]}" -eq 1 ]] || fail "expected exactly one supervised packaged Xray child, found ${#matches[@]}"
  printf '%s\n' "${matches[0]}"
}

assert_core_crash_visible() {
  local status_output doctor_output attempt status_code doctor_code observed=false
  status_output="${E2E_ARTIFACT_DIR}/installed-user-core-crash-status.txt"
  doctor_output="${E2E_ARTIFACT_DIR}/installed-user-core-crash-doctor.txt"
  for attempt in $(seq 1 50); do
    set +e
    run_user_podlaz 20s status >"${status_output}" 2>&1
    status_code=$?
    run_user_podlaz 20s debug doctor >"${doctor_output}" 2>&1
    doctor_code=$?
    set -e
    if [[ "${status_code}" == "3" && "${doctor_code}" == "3" ]] && \
        grep -F 'core exited unexpectedly; inspect podlaz debug logs --core' "${doctor_output}" >/dev/null; then
      observed=true
      break
    fi
    sleep 0.2
  done
  [[ "${observed}" == "true" ]] || fail "Xray child crash was not published through status/doctor"
  grep -Fx 'Status: Unknown' "${status_output}" >/dev/null || fail "core crash status is not Unknown"
}

assert_recovery_clean() {
  local output
  output="$(mktemp "${E2E_TMP_ROOT}/installed-user-recover.XXXXXX")"
  if ! run_user_podlaz 20s debug recover --json >"${output}" 2>/dev/null; then
    rm -f -- "${output}"
    fail "ordinary-user recovery inspection failed"
  fi
  if ! assert_clean_recovery_json_file "${output}"; then
    rm -f -- "${output}"
    fail "ordinary-user recovery inspection is not clean"
  fi
  rm -f -- "${output}"
}

setup_isolated_xdg installed-user-lifecycle
assert_ordinary_user_socket_boundary
install_authorization_fixture
import_profile_privately

log "verify packaged ordinary-user authorization boundary"
assert_pkcheck unavailable connect-proxy-only 30s debug proxy "${PROFILE_SELECTOR}"
assert_status_disconnected
wait_for_listener_state absent '127.0.0.1:1080'
wait_for_listener_state absent '127.0.0.1:8080'
assert_pkcheck allow connect-proxy-only 60s debug proxy "${PROFILE_SELECTOR}"
assert_connected_proxy
wait_for_listener_state present '127.0.0.1:1080'
wait_for_listener_state present '127.0.0.1:8080'

log "verify supervised packaged Xray crash convergence"
xray_pid="$(find_packaged_xray_child)"
sudo -n kill -KILL "${xray_pid}"
assert_core_crash_visible
sudo -n systemctl is-active --quiet podlazd.service || fail "podlazd.service stopped after Xray child crash"
wait_for_listener_state absent '127.0.0.1:1080'
wait_for_listener_state absent '127.0.0.1:8080'
assert_pkcheck allow disconnect 60s disconnect
assert_status_disconnected
assert_recovery_clean
wait_for_listener_state absent '127.0.0.1:1080'
wait_for_listener_state absent '127.0.0.1:8080'
if sudo -n test -e /run/podlaz/generated/xray.json; then
  fail "generated Xray runtime config remained after crash disconnect"
fi
assert_artifacts_do_not_contain_sensitive_values "installed-user-lifecycle" "${PROFILE_URI}"

log "installed-user lifecycle acceptance completed"
