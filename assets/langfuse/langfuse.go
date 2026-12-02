// Package langfuse embeds Langfuse's Claude Code transcript hook (langfuse_hook.py, vendored MIT —
// see SOURCE and LICENSE). Sessions run it from $STACKBOARD_HOOKS_DIR/langfuse/ through `uv run --script`
// (or a python3 that has the SDK); the keys ride the hook command, never the session env.
package langfuse

import _ "embed"

//go:embed langfuse_hook.py
var Hook []byte
