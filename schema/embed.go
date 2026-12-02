// Package schema embeds the /api/v2 wire contract: one JSON Schema document per resource group plus
// routes.json, exported from the TypeScript host's zod schemas by tools/export-contract. Regenerate,
// never hand-edit.
package schema

import "embed"

//go:embed v2/*.json
var V2 embed.FS
