#!/usr/bin/env bash
set -euo pipefail

version="${REQUESTED_VERSION:-}"
if [[ -z "${version}" ]]; then
  version="$(gh release view --json tagName --jq .tagName)"
fi
version="${version#v}"
[[ "${version}" =~ ^[0-9]+[.][0-9]+[.][0-9]+$ ]] || {
  echo "Expected a release version in MAJOR.MINOR.PATCH or vMAJOR.MINOR.PATCH format" >&2
  exit 1
}
# Resolve the tag to the commit embedded in the binary, even for an annotated tag.
commit="$(gh api "repos/${GH_REPO}/commits/refs/tags/v${version}" --jq '.sha')"
[[ "${commit}" =~ ^[a-f0-9]{40}$ ]] || exit 1
gh release download "v${version}" --pattern SHA256SUMS --dir "${RUNNER_TEMP}"
digest="$(awk -v asset="podlaz_${version}_linux_amd64.deb" '$2 == asset {print $1}' "${RUNNER_TEMP}/SHA256SUMS")"
[[ "${digest}" =~ ^[a-f0-9]{64}$ ]] || {
  echo "Expected one amd64 package checksum for v${version}" >&2
  exit 1
}
{
  echo "version=${version}"
  echo "commit=${commit}"
  echo "digest=${digest}"
} >>"${GITHUB_OUTPUT}"
