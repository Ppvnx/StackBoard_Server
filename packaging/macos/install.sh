#!/bin/sh
# StackBoard for macOS, in one line:
#
#   curl -fsSL https://github.com/Ppvnx/StackBoard_Server/releases/latest/download/install.sh | sh
#
# Downloads the latest DMG and copies the app into /Applications, or into ~/Applications when
# the user may not write /Applications (a managed Mac grants no admin). curl sets no
# quarantine flag, so a build that is signed but not notarized opens straight
# away instead of sending the user to System Settings → Privacy & Security → Open
# Anyway. Re-running it is the update.
set -eu
# ponytail: the release repo is fixed; STACKBOARD_REPO only exists to test a fork.
REPO="${STACKBOARD_REPO:-Ppvnx/StackBoard_Server}"
# STACKBOARD_VERSION=v1.0.40 installs that release instead of the latest — a rollback
# (`stackboard update <tag>`, the app's Check for Updates ▸ Install).
DMG_URL="https://github.com/$REPO/releases/latest/download/StackBoard.dmg"
[ -z "${STACKBOARD_VERSION:-}" ] || DMG_URL="https://github.com/$REPO/releases/download/$STACKBOARD_VERSION/StackBoard.dmg"
# Where the app goes. /Applications needs admin and a managed Mac grants the user none, so fall back
# to ~/Applications — macOS treats it as a real app folder (Launchpad, Spotlight, `open`), and the
# CLI already looks there (clientAppCandidates, internal/cli/show.go). An existing install is
# updated where it stands; replacing one needs write on its PARENT, not on the bundle itself.
APP=/Applications/StackBoard.app
if [ -d "$APP" ]; then
  [ -w /Applications ] || { echo "$APP needs admin to replace. Drag it to the Trash in Finder, then re-run this." >&2; exit 1; }
elif [ -d "$HOME/Applications/StackBoard.app" ] || [ ! -w /Applications ]; then
  APP="$HOME/Applications/StackBoard.app"
fi
mkdir -p "$(dirname "$APP")"

[ "$(uname -s)" = Darwin ] || { echo "StackBoard's installer is for macOS." >&2; exit 1; }
[ "$(uname -m)" = arm64 ] || { echo "This StackBoard build needs an Apple Silicon Mac." >&2; exit 1; }

TMP=$(mktemp -d)
trap 'hdiutil detach -quiet "$TMP/mnt" 2>/dev/null || true; rm -rf "$TMP"' EXIT

echo "Downloading StackBoard ${STACKBOARD_VERSION:-}…"
curl -fL --progress-bar -o "$TMP/StackBoard.dmg" "$DMG_URL"
hdiutil attach -quiet -nobrowse -readonly -mountpoint "$TMP/mnt" "$TMP/StackBoard.dmg"

# An update: quit the app, then stop the host it bundles before its files are replaced —
# the stop → replace → start `stackboard rebuild` does (the client is generated from the
# host's schemas, so an old host must not serve a new app). Task sessions live in the
# PTY daemon and survive the stop. A host that was running is started again from the new
# bundle below, before the app opens: the app starts one at launch only when its window shows
# THIS Mac's host, and the selection it reopens on may be another Mac's. The host binary is
# the one the bundle's bundle.json names as `exec` (scripts/install-cli.sh reads it the same way).
osascript -e 'quit app "StackBoard"' 2>/dev/null || true
HOST="$APP/Contents/Resources/host"
EXEC=$(sed -n 's/^[[:space:]]*"exec"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$HOST/bundle.json" 2>/dev/null | head -1)
WAS_UP=
if [ -n "$EXEC" ] && [ -x "$HOST/$EXEC" ]; then
  curl -s -m 3 -o /dev/null http://localhost:8442/api/v2/version && WAS_UP=1
  "$HOST/$EXEC" stop >/dev/null 2>&1 || true
fi
rm -rf "$APP"
ditto "$TMP/mnt/StackBoard.app" "$APP"
echo "Installed $APP"

# What the bundled host runs, on a Mac that has none of it — no Homebrew, no sudo, no Go (only a
# third-party extension builds with Go). ~/.local/bin is where Claude Code installs itself, and the
# app puts it on the host's PATH.
BIN="$HOME/.local/bin"
mkdir -p "$BIN"
PATH="$BIN:$PATH"
has() { command -v "$1" >/dev/null 2>&1; }

# git: /usr/bin/git is only a stub until Apple's Command Line Tools are installed.
if ! xcode-select -p >/dev/null 2>&1; then
  echo "Installing Apple's Command Line Tools (git) — finish it in the dialog that opens."
  xcode-select --install 2>/dev/null || true
fi

if ! has gh; then
  echo "Installing the GitHub CLI (gh)…"
  V=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/cli/cli/releases/latest)
  V=${V##*/v}
  curl -fsSL -o "$TMP/gh.zip" "https://github.com/cli/cli/releases/download/v$V/gh_${V}_macOS_arm64.zip"
  ditto -x -k "$TMP/gh.zip" "$TMP/gh"
  cp "$TMP/gh/gh_${V}_macOS_arm64/bin/gh" "$BIN/gh"
fi

# jq draws each agent's statusline; macOS 15+ ships it.
if ! has jq; then
  curl -fsSL -o "$BIN/jq" https://github.com/jqlang/jq/releases/latest/download/jq-macos-arm64
  chmod +x "$BIN/jq"
fi

if ! has claude; then
  echo "Installing Claude Code (claude)…"
  curl -fsSL https://claude.ai/install.sh | bash
fi

# So a terminal finds them too (`gh auth login`, `claude`). ponytail: zsh is macOS's default shell.
if ! grep -qs '\.local/bin' "$HOME/.zprofile" "$HOME/.zshrc"; then
  echo 'export PATH="$HOME/.local/bin:$PATH"' >> "$HOME/.zprofile"
fi

# ponytail: the old bundle's exec name, which has never changed; a new one that does just
# fails here and the app starts its host at launch, as before.
if [ -n "$WAS_UP" ]; then
  "$HOST/$EXEC" start --https >/dev/null 2>&1 || echo "The host did not start again — the app will try at launch."
fi
open "$APP"
echo "StackBoard is open. Sign in once, in a NEW terminal window: gh auth login, then claude."
