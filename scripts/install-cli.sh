#!/bin/sh
# M3-F4 (D2) — put the bundled `stackboard` CLI on PATH.
#
#   bash scripts/install-cli.sh <bundle-root> [dest-dir]
#
# <bundle-root> is a host bundle — `dist/host` from `stackboard bundle`, or
# `StackBoard.app/Contents/Resources/host` in the installed app; the bundle
# carries this script and the launcher template (internal/bundle stages both).
# `dest-dir` defaults to `/usr/local/bin`, the only writable directory on macOS's
# default login PATH (see `packaging/macos/stackboard-launcher` for why the other
# two candidates are not).
#
# This is the ONE install path. The app's "Install command-line tool" offer runs
# this same script through `osascript … with administrator privileges`, so the
# terminal install and the one-click install cannot produce different launchers
# — which is the failure this script exists to prevent, not the typing it saves.
#
# `/usr/local/bin` is `root:wheel` on a stock Mac, so this needs administrator
# access. Three cases, and only three:
#
#   already root  — elevated by `osascript` or by the re-exec below. Install,
#                   handing ownership to the human, so a later reinstall (an app
#                   update, a rebundle) does not ask for a password a second
#                   time. That is what makes the app's offer a ONE-time prompt.
#   dest writable — a directory the user owns (a custom STACKBOARD_CLI_DEST, or
#                   a `/usr/local/bin` Homebrew has already chowned). No sudo.
#   neither       — re-exec under `sudo`, which prompts in the terminal it was
#                   run from. `sudo` sets `SUDO_USER`, which is how the elevated
#                   pass below learns whose the launcher should be.
#
# The one-click path cannot use `SUDO_USER` (`osascript` elevates without sudo),
# so it names the owner in `STACKBOARD_CLI_OWNER`. That is the only reason the
# variable exists, and the desktop app (the client's `cli_install.dart`) is its
# only writer.
set -eu

BUNDLE=${1:-}
DEST=${2:-${STACKBOARD_CLI_DEST:-/usr/local/bin}}
[ -n "$BUNDLE" ] || { echo "usage: install-cli.sh <bundle-root> [dest-dir]" >&2; exit 2; }
BUNDLE=$(cd -- "$BUNDLE" 2>/dev/null && pwd) || { echo "no such directory: $1" >&2; exit 1; }

MANIFEST=$BUNDLE/bundle.json
[ -f "$MANIFEST" ] || { echo "not a host bundle (no bundle.json): $BUNDLE" >&2; exit 1; }

# `exec` (the Go host binary, which is also the CLI) is read out of the manifest
# rather than hard-coded, because naming the path is the whole reason the
# bundler writes it there. `sed` rather than jq: this runs on a machine with no
# toolchain, and the file is machine-written one key per line.
field() {
  sed -n "s/^[[:space:]]*\"$1\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$MANIFEST" | head -1
}
EXEC=$(field exec)
[ -n "$EXEC" ] || { echo "not a Go host bundle (bundle.json names no exec): $BUNDLE" >&2; exit 1; }
EXEC=$BUNDLE/$EXEC
TEMPLATE=$BUNDLE/packaging/macos/stackboard-launcher

for f in "$EXEC" "$TEMPLATE"; do
  [ -f "$f" ] || { echo "incomplete bundle — missing $f" >&2; exit 1; }
done

TMP=$(mktemp -t stackboard-launcher)
trap 'rm -f "$TMP"' EXIT
# The substituted values are user-typed absolute paths, and they cross TWO
# layers that give characters meaning. The template quotes them with `'…'`, so
# only `'` has to be escaped for the shell; then `\` (sed's own escape), `&`
# ("the whole match") and `|` (the delimiter below) are escaped for sed's
# REPLACEMENT text. Unescaped, a volume named `Work & Home` renders a launcher
# that cannot run — and one named `A|B` aborts the sed.
quote() { printf '%s' "$1" | sed -e "s/'/'\\\\''/g" -e 's/[\\&|]/\\&/g'; }
# `|` as the delimiter: the substituted values are absolute paths full of `/`.
sed -e "s|@EXEC@|$(quote "$EXEC")|g" "$TEMPLATE" >"$TMP"

if [ "$(id -u)" = 0 ]; then
  OWNER=${STACKBOARD_CLI_OWNER:-${SUDO_USER:-root}}
  mkdir -p "$DEST"
  install -m 755 -o "$OWNER" -g admin "$TMP" "$DEST/stackboard"
elif [ -w "$DEST" ]; then
  install -m 755 "$TMP" "$DEST/stackboard"
elif [ -w "$DEST/stackboard" ]; then
  # The launcher itself is writable while its DIRECTORY is not: an earlier elevated install handed
  # it to this user (the `install -o "$OWNER"` above). Rewriting it in place is then the only way to
  # update the CLI on a managed Mac, which grants the user no admin to re-elevate with. `cp`, not
  # `install` — install stages a temp file in the directory first, the one permission that is
  # missing here.
  cp "$TMP" "$DEST/stackboard" && chmod 755 "$DEST/stackboard"
else
  echo "$DEST needs administrator access — re-running under sudo" >&2
  rm -f "$TMP"  # `exec` replaces this shell, so the EXIT trap never fires
  exec sudo -- "$0" "$BUNDLE" "$DEST"
fi

# Prove the thing that was just installed actually runs. `--help` is the one verb
# that touches neither the network nor the server, so this exercises exactly the
# link that can silently be wrong — the bundled binary executing at all — and
# nothing else. Without it a launcher pointing at a moved or non-executable
# runtime installs "successfully" and only fails the first time an agent session
# reaches for it, which is the silence this card exists to close.
"$DEST/stackboard" --help >/dev/null || {
  # And do not leave behind the launcher that just failed its own check. The
  # app's offer reads the file's mere EXISTENCE as "already installed"
  # (`cliInstalledProbeProvider`), so a broken one left here suppresses the
  # banner on every machine whose preference is absent — and `stackboard` stays
  # broken for every agent session, which is the silence this probe exists to end.
  rm -f "$DEST/stackboard"
  echo "installed $DEST/stackboard, but it did not run — removed it again" >&2
  exit 1
}
echo "installed $DEST/stackboard -> $EXEC"
