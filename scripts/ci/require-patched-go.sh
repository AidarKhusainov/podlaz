#!/usr/bin/env bash
set -euo pipefail

# Go 1.26.12 and 1.27.5 include the fixes for GO-2026-7049, GO-2026-7051 and GO-2026-7052.
# Keep the module's go 1.26.0 language/graph compatibility floor unchanged.
usage() {
  echo "usage: $0 [--binary <compiled-Go-binary>]" >&2
  exit 2
}

case "$#" in
  0)
    version="$(go env GOVERSION)"
    subject="selected compiler"
    ;;
  2)
    [[ "$1" == --binary ]] || usage
    metadata="$(go version -m "$2")" || {
      echo "cannot inspect Go build metadata: $2" >&2
      exit 1
    }
    version="$(awk 'NR == 1 {print $2}' <<< "${metadata}")"
    subject="binary $2"
    ;;
  *)
    usage
    ;;
esac

if [[ "${version}" =~ ^go([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
  major="${BASH_REMATCH[1]}"
  minor="${BASH_REMATCH[2]}"
  patch="${BASH_REMATCH[3]}"
  if (( major > 1 ||
        (major == 1 && (minor > 27 ||
                        (minor == 27 && patch >= 5) ||
                        (minor == 26 && patch >= 12))) )); then
    echo "patched Go toolchain verified: ${version} (${subject})"
    exit 0
  fi
fi

echo "${subject} ${version:-unknown} requires a patched Go toolchain (>=1.26.12 on Go 1.26, >=1.27.5 on Go 1.27); refusing release candidate" >&2
exit 1
