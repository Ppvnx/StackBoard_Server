#!/usr/bin/env bash
# The conformance suite: the Go packages under conformance/ (`go test -tags conformance`), each
# booting its own isolated host against one binary.
#
#   conformance/run.sh                                      # everything
#   conformance/run.sh -run TestTasks ./conformance/api-v2  # any go test args
#
# Target: the binary at $STACKBOARD_BIN, else one `go build ./cmd/stackboard` shared by every package.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)

if [ -z "${STACKBOARD_BIN:-}" ]; then
  tmp=$(mktemp -d "${TMPDIR:-/tmp}/stackboard-bin-XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  (cd "$ROOT" && go build -o "$tmp/stackboard" ./cmd/stackboard)
  export STACKBOARD_BIN="$tmp/stackboard"
fi

[ $# -gt 0 ] || set -- ./conformance/...
cd "$ROOT" && go test -tags conformance -count=1 "$@"
