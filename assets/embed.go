// Package assets embeds the files sessions read from disk, laid out as the TypeScript host's runtime
// tree: hooks/ (the POSIX statusline, pi's extension, Langfuse's hook), lib/pr_actions.mjs (which
// pi's extension imports as ../lib/ to deny a PR write while the host is down) and the
// dependency-free MCP server a remote session runs under Node. Copied from the TypeScript host
// unchanged but for scrubbed comments; internal/assets materialises them. The hooks, the statusline's
// exec form and agy's hook are the binary itself (`stackboard hook …`).
package assets

import "embed"

//go:embed hooks lib mcp-servers
var Runtime embed.FS
