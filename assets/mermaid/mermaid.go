// Package mermaid embeds Mermaid's browser build, mermaid.min.js (mermaid@11.17.2 from npm, verified
// against its registry sha512; MIT, LICENSE beside it), vendored unmodified. Mermaid is a browser
// library with no Go equivalent, so internal/mermaid evaluates it inside headless Chrome — JavaScript
// that runs only in a browser, one of the repo's deliberate exceptions to "no JavaScript".
package mermaid

import _ "embed"

//go:embed mermaid.min.js
var Library string
