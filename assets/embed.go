// Package assets embeds the files sessions read from disk, laid out as the TypeScript host's runtime
// tree: hooks/ (the POSIX statusline, pi's extension, Langfuse's hook) and lib/pr_actions.mjs (which
// pi's extension imports as ../lib/ to deny a PR write while the host is down). Copied from the
// TypeScript host unchanged but for scrubbed comments; internal/assets materialises them. The hooks,
// the statusline's exec form, agy's hook and the MCP server are the binary itself (`stackboard hook …`,
// `stackboard mcp agent-state`), locally and on a remote host alike.
package assets

import "embed"

//go:embed hooks lib
var Runtime embed.FS
