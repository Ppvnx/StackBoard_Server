// Package extensions embeds the BUNDLED extension manifests (extensions/<id>/stackboard-extension.json):
// the integrations whose code is compiled into the host, each carrying only `owns` — the seams its
// one switch withdraws. internal/ext reads them; the files ship byte-identical to the TypeScript host's
// (one help text's example hostname is neutral here).
package extensions

import "embed"

//go:embed */stackboard-extension.json
var FS embed.FS

// Locales is the language extension's translations: language/locales/<code>.json, English → text.
//
//go:embed language/locales/*.json
var Locales embed.FS
