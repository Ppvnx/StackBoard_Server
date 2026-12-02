// Package runner embeds runner.mjs, the Node side of the out-of-process extension runtime: one
// `node runner.mjs` per active installed extension, speaking newline-delimited JSON-RPC 2.0 with the
// host over stdin/stdout (internal/ext/runtime.go is the other end).
package runner

import _ "embed"

//go:embed runner.mjs
var Source []byte
