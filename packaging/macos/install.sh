#!/bin/sh
# StackBoard for macOS, in one line:
#
#   curl -fsSL https://github.com/Ppvnx/StackBoard_Server/releases/latest/download/install.sh | sh
#
# Downloads the latest DMG and copies the app into /Applications. curl sets no
# quarantine flag, so a build that is signed but not notarized opens straight
# away instead of sending the user to System Settings → Privacy & Security → Open
# Anyway. Re-running it is the update.
set -eu
# ponytail: the release repo is fixed; STACKBOARD_REPO only exists to test a fork.
REPO="${STACKBOARD_REPO:-Ppvnx/StackBoard_Server}"
APP=/Applications/StackBoard.app

[ "$(uname -s)" = Darwin ] || { echo "StackBoard's installer is for macOS." >&2; exit 1; }
[ "$(uname -m)" = arm64 ] || { echo "This StackBoard build needs an Apple Silicon Mac." >&2; exit 1; }

TMP=$(mktemp -d)
trap 'hdiutil detach -quiet "$TMP/mnt" 2>/dev/null || true; rm -rf "$TMP"' EXIT

echo "Downloading StackBoard…"
curl -fL --progress-bar -o "$TMP/StackBoard.dmg" "https://github.com/$REPO/releases/latest/download/StackBoard.dmg"
hdiutil attach -quiet -nobrowse -readonly -mountpoint "$TMP/mnt" "$TMP/StackBoard.dmg"

# An update: quit the app, then stop the host it bundles before its files are replaced —
# the stop → replace → start `stackboard rebuild` does (the client is generated from the
# host's schemas, so an old host must not serve a new app). Task sessions live in the
# PTY daemon and survive the stop; the new app starts its own host on launch. The host
# binary is the one the bundle's bundle.json names as `exec` (scripts/install-cli.sh
# reads it the same way).
osascript -e 'quit app "StackBoard"' 2>/dev/null || true
HOST="$APP/Contents/Resources/host"
EXEC=$(sed -n 's/^[[:space:]]*"exec"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$HOST/bundle.json" 2>/dev/null | head -1)
if [ -n "$EXEC" ] && [ -x "$HOST/$EXEC" ]; then
  "$HOST/$EXEC" stop >/dev/null 2>&1 || true
fi
rm -rf "$APP"
ditto "$TMP/mnt/StackBoard.app" "$APP"

echo "Installed $APP"
open "$APP"
