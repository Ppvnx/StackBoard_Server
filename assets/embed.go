// Package assets embeds the files sessions read from disk, laid out as the TypeScript host's runtime
// tree: hooks/ (the POSIX statusline, pi's extension, Langfuse's hook), copied from the TypeScript
// host, and opencode's plugin; internal/assets materialises them. The hooks, the
// statusline's exec form, agy's hook and the MCP server are the binary itself (`stackboard hook …`,
// `stackboard mcp agent-state`), locally and on a remote host alike.
//
// The host runs no JavaScript. Four of our files are JavaScript because a runtime that is not ours
// loads them — deliberate exceptions: hooks/pi-extension.mjs and hooks/opencode-plugin.mjs (pi and
// opencode load them in-process; each calls back into `stackboard hook pr-deny`), meet/ (Chrome's content and extension scripts) and
// playwright/playwright-shared-login.cjs (@playwright/mcp's --init-page hook, in its own Node).
// mermaid/mermaid.min.js is a vendored library, run in headless Chrome.
package assets

import "embed"

//go:embed hooks
var Runtime embed.FS
