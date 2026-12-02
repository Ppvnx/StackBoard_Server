// Package assets embeds the scripts sessions run from disk, laid out as the TypeScript host's runtime
// tree: hooks/ (the statusline, agy's hook, pi's extension, the PreToolUse transport a REMOTE session
// runs), lib/pr_actions.mjs (which hooks/*.mjs import as ../lib/ to deny a PR write while the host is
// down) and the dependency-free MCP server a remote session runs under Node. Copied from the
// TypeScript host unchanged but for scrubbed comments; internal/assets materialises them.
package assets

import "embed"

//go:embed hooks lib mcp-servers
var Runtime embed.FS
