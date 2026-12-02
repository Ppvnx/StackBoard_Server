// Package mermaid embeds the Mermaid → SVG sidecar (mermaid-render.mjs, byte-identical to the TS host's
// scripts/mermaid-render.mjs) and the npm manifest + lockfile of its two dependencies (jsdom, mermaid).
// Mermaid is a browser library with no Go equivalent; it renders in a Node child process of its own.
package mermaid

import _ "embed"

var (
	//go:embed mermaid-render.mjs
	Script []byte
	//go:embed package.json
	PackageJSON []byte
	//go:embed package-lock.json
	PackageLock []byte
)
