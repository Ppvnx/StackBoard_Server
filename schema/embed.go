// Package schema embeds the /api/v2 wire contract: one JSON Schema document per resource group plus
// routes.json, first exported from the TypeScript host's zod schemas. That host is retired: edit the
// contract here, with the handler it describes.
package schema

import "embed"

//go:embed v2/*.json
var V2 embed.FS
