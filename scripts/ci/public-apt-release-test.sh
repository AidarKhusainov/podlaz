#!/usr/bin/env bash
set -euo pipefail

tmp="$(mktemp -d)"
trap 'rm -rf -- "${tmp}"' EXIT
export GITHUB_OUTPUT="${tmp}/output"
export RUNNER_TEMP="${tmp}"
export GH_REPO=example/podlaz

gh() {
  case "$1 $2" in
    "release view") printf '%s\n' v1.2.3 ;;
    # An annotated tag object and its underlying commit have distinct IDs.
    "api repos/example/podlaz/git/ref/tags/v1.2.3") printf '%040d\n' 43 ;;
    "api repos/example/podlaz/commits/refs/tags/v1.2.3")
      [[ "$3" == --jq && "$4" == .sha ]] || return 1
      printf '%040d\n' 42
      ;;
    "release download")
      [[ "$3" == v1.2.3 ]] || return 1
      printf '%064d  podlaz_%s_linux_amd64.deb\n' 1 "${ASSET_VERSION:-1.2.3}" >"${RUNNER_TEMP}/SHA256SUMS"
      ;;
    *) return 1 ;;
  esac
}
export -f gh
for requested in '' 1.2.3 v1.2.3; do
  : >"${GITHUB_OUTPUT}"
  REQUESTED_VERSION="${requested}" bash scripts/ci/public-apt-release.sh
  grep -Fxq 'version=1.2.3' "${GITHUB_OUTPUT}"
  grep -Fxq "commit=$(printf '%040d' 42)" "${GITHUB_OUTPUT}"
  grep -Fxq "digest=$(printf '%064d' 1)" "${GITHUB_OUTPUT}"
done
for bad in v1.2.3-rc1 '1.2.3 extra' vv1.2.3; do
  if REQUESTED_VERSION="${bad}" bash scripts/ci/public-apt-release.sh; then
    echo "accepted invalid release" >&2
    exit 1
  fi
done
if ASSET_VERSION=1.2.30 REQUESTED_VERSION=1.2.3 bash scripts/ci/public-apt-release.sh; then
  echo "accepted checksum for a different version" >&2
  exit 1
fi
