#!/usr/bin/env bash
# The conformance suite: node --test over every *.test.mjs in this directory, or the files named.
#
#   conformance/run.sh [--node-test-flag=value ...] [file ...]
#   conformance/run.sh events-v2.test.mjs api-v2/tasks.test.mjs
#   conformance/run.sh --test-reporter=spec --test-reporter-destination=stdout \
#                      --test-reporter="$PWD/conformance/tally.mjs" --test-reporter-destination=tally.tsv
#
# Target: the Go binary built from this repo (helpers/host.mjs builds it; STACKBOARD_BIN names a
# prebuilt one). STACKBOARD_CONFORMANCE_TS=<checkout> runs the same files against the TypeScript host:
# booting it writes a build dir into its tree, so it runs on a MIRROR of that checkout with this
# directory laid in as its test/ — the checkout itself is only read.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)

# better-sqlite3, node-pty: native, built for an even-major LTS. Fall back to nvm's newest one.
node_ok() { "$1" -e 'const m=+process.versions.node.split(".")[0]; process.exit(m>=20&&m%2===0?0:1)' 2>/dev/null; }
NODE=${NODE:-node}
if ! node_ok "$NODE"; then
  NODE=$(ls -d "$HOME"/.nvm/versions/node/v[0-9]*/bin/node 2>/dev/null | sort -V | while read -r n; do node_ok "$n" && echo "$n"; done | tail -1)
  [ -n "$NODE" ] || { echo "run.sh: needs an even-major Node >= 20 (set NODE=/path/to/node)" >&2; exit 1; }
fi
export PATH="$(dirname "$NODE"):$PATH"

flags=() files=()
for a in "$@"; do
  case "$a" in
    -*) flags+=("$a") ;;
    *) a=${a##*conformance/}; files+=("${a#test/}") ;;
  esac
done
if [ ${#files[@]} -eq 0 ]; then
  while IFS= read -r f; do files+=("$f"); done < <(cd "$HERE" && find . -name node_modules -prune -o -name '*.test.mjs' -print | sed 's|^\./||' | sort)
fi

if [ -z "${STACKBOARD_CONFORMANCE_TS:-}" ]; then
  [ -d "$HERE/node_modules" ] || (cd "$HERE" && npm ci --no-audit --no-fund)
  cd "$HERE"
  exec "$NODE" --test ${flags[@]+"${flags[@]}"} "${files[@]}"
fi

TS=$(cd "$STACKBOARD_CONFORMANCE_TS" && pwd)
export STACKBOARD_CONFORMANCE_TS=$TS
[ -d "$TS/node_modules" ] || { echo "run.sh: $TS has no node_modules — install it there first" >&2; exit 1; }
tmp=${TMPDIR:-/tmp}
MIRROR="${tmp%/}/stackboard-conformance-$(printf %s "$TS" | shasum | cut -c1-8)"

# The checkout minus its git dir, build caches and its own test/ (this tree replaces it). Excluded
# paths survive --delete, which is what keeps the hardlinked node_modules and the Next build cache.
rsync -a --delete --exclude .git/ --exclude node_modules/ --exclude .next/ --exclude .next-test/ \
  --exclude dist/ --exclude flutter_client/build/ --exclude flutter_client/.dart_tool/ --exclude /test/ \
  "$TS/" "$MIRROR/"
rsync -a --delete --exclude node_modules/ --exclude package.json --exclude package-lock.json \
  --exclude run.sh --exclude BASELINE.md --exclude .gitignore "$HERE/" "$MIRROR/test/"

# node_modules hardlinked (a symlink is refused by Turbopack), relinked when the checkout's moved on
# or the links are old enough for macOS's tmp cleaner to have emptied them file by file.
stamp="$MIRROR/node_modules/.conformance-linked"
if [ ! -f "$stamp" ] || [ "$TS/node_modules" -nt "$stamp" ] || [ -n "$(find "$stamp" -mtime +1)" ]; then
  rm -rf "$MIRROR/node_modules"
  cp -al "$TS/node_modules" "$MIRROR/node_modules"
  touch "$stamp"
fi

# Its own git repo, staged: the suite registers the checkout as a repo, and some tests ask git
# what is tracked. Never the real one's .git.
[ -f "$MIRROR/.git/HEAD" ] || { rm -rf "$MIRROR/.git"; git -C "$MIRROR" init -q; }
git -C "$MIRROR" add -A >/dev/null 2>&1

cd "$MIRROR"
exec "$NODE" --test ${flags[@]+"${flags[@]}"} "${files[@]/#/test/}"
