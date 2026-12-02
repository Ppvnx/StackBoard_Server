#!/usr/bin/env bash
# The conformance suite: the Go packages under conformance/ (`go test -tags conformance`, each booting
# its own isolated host) and, until they are ported, node --test over the remaining *.test.mjs files.
#
#   conformance/run.sh                                   # everything
#   conformance/run.sh -run TestTasks ./conformance/api-v2  # go test args: only the Go half
#   conformance/run.sh events-v2.test.mjs                # .mjs files: only the JS half
#
# Target: the binary at $STACKBOARD_BIN, else one `go build ./cmd/stackboard` shared by both halves.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(dirname "$HERE")

goargs=() files=()
for a in "$@"; do
  case "$a" in
    *.mjs) a=${a##*conformance/}; files+=("$a") ;;
    *) goargs+=("$a") ;;
  esac
done
rungo=1 runjs=1
[ ${#files[@]} -gt 0 ] && [ ${#goargs[@]} -eq 0 ] && rungo=0
[ ${#goargs[@]} -gt 0 ] && [ ${#files[@]} -eq 0 ] && runjs=0
if [ $runjs = 1 ] && [ ${#files[@]} -eq 0 ]; then
  while IFS= read -r f; do files+=("$f"); done < <(cd "$HERE" && find . -name node_modules -prune -o -name '*.test.mjs' -print | sed 's|^\./||' | sort)
  [ ${#files[@]} -gt 0 ] || runjs=0
fi

if [ -z "${STACKBOARD_BIN:-}" ]; then
  tmp=$(mktemp -d "${TMPDIR:-/tmp}/stackboard-bin-XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  (cd "$ROOT" && go build -o "$tmp/stackboard" ./cmd/stackboard)
  export STACKBOARD_BIN="$tmp/stackboard"
fi

status=0
if [ $rungo = 1 ]; then
  [ ${#goargs[@]} -gt 0 ] || goargs=(./conformance/...)
  (cd "$ROOT" && go test -tags conformance -count=1 "${goargs[@]}") || status=$?
fi

if [ $runjs = 1 ]; then
  # better-sqlite3 is native, built for an even-major LTS. Fall back to nvm's newest one.
  node_ok() { "$1" -e 'const m=+process.versions.node.split(".")[0]; process.exit(m>=20&&m%2===0?0:1)' 2>/dev/null; }
  NODE=${NODE:-node}
  if ! node_ok "$NODE"; then
    NODE=$(ls -d "$HOME"/.nvm/versions/node/v[0-9]*/bin/node 2>/dev/null | sort -V | while read -r n; do node_ok "$n" && echo "$n"; done | tail -1)
    [ -n "$NODE" ] || { echo "run.sh: needs an even-major Node >= 20 (set NODE=/path/to/node)" >&2; exit 1; }
  fi
  export PATH="$(dirname "$NODE"):$PATH"
  [ -d "$HERE/node_modules" ] || (cd "$HERE" && npm ci --no-audit --no-fund)
  (cd "$HERE" && "$NODE" --test "${files[@]}") || status=$?
fi
exit $status
