# schema/v2 — the /api/v2 wire contract

Exported from the TypeScript host's zod schemas (`lib/api_v2/schemas/*.ts`, `primitives.ts`); that host
is retired, so this is the source now — edit it with the Go handler it describes. `internal/contract`
embeds and enforces it, and the client generates its models from it.

- `<group>.json` — JSON Schema 2020-12, one per schema group. `$defs.<name>` is the **output** shape (what a
  response ships after zod's parse: defaults filled, `0/1` → boolean, unknown keys rejected).
  `$defs.<name>.input` is the **input** shape (what a request may send), present only where it differs.
- `routes.json` — `routes["METHOD /path"]` → `{body, response}` refs relative to this directory, with Go
  ServeMux wildcards (`{id}`, `{path...}`); `raw: true` marks a handler with no JSON contract (SSE, bytes,
  CORS preflight, extension passthrough). Inline route schemas live in its `$defs`.

Annotations JSON Schema cannot enforce: `x-trim` (zod trims the value before the handler sees it — a Go
handler must `strings.TrimSpace` it) and `x-discriminator` (a discriminated union's tag property).
