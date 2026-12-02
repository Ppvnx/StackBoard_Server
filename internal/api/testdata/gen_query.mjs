#!/usr/bin/env node
// Regenerates zod_query.json: query strings run through the TypeScript host's own zod (its
// node_modules, read-only), exactly as its routes parse them —
// `schema.safeParse(Object.fromEntries(new URLSearchParams(q)))`.
//
//   node internal/api/testdata/gen_query.mjs /path/to/StackBoard
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const ts = process.argv[2];
if (!ts) throw new Error("usage: gen_query.mjs <StackBoard checkout>");
const { z } = createRequire(path.join(path.resolve(ts), "package.json"))("zod");

// pageParams (lib/api_v2/primitives.ts), and the two other chains query schemas use.
const schemas = {
  page: z.object({
    limit: z.coerce.number().int().min(1).max(500).default(100),
    cursor: z.string().optional(),
  }),
  filter: z.object({
    task_id: z.coerce.number().int().positive().optional(),
    role: z.string().min(1).optional(),
  }),
};

const queries = {
  page: [
    "", "limit=abc", "limit=0", "limit=501", "limit=1.5", "limit=501.5", "limit=", "limit=%20",
    "limit=10&cursor=x", "limit=7&limit=9", "limit=1e2", "limit=0x10", "limit=0b11", "limit=-3",
    "limit=Infinity", "limit=-Infinity", "limit=1e400", "limit=9007199254740992",
    "limit=-9007199254740993", "limit=1_0", "limit=%2B5", "limit=.5e1", "cursor=", "limit=abc&cursor=1",
  ],
  filter: ["task_id=0", "task_id=-1", "role=", "task_id=2.5&role=", "task_id=abc", "task_id=1&role=x", ""],
};

const out = [];
for (const [schema, list] of Object.entries(queries)) {
  for (const q of list) {
    const r = schemas[schema].safeParse(Object.fromEntries(new URLSearchParams(q)));
    out.push({ schema, query: q, ...(r.success ? { data: r.data } : { issues: r.error.issues }) });
  }
}
const dest = path.join(path.dirname(fileURLToPath(import.meta.url)), "zod_query.json");
fs.writeFileSync(dest, JSON.stringify(out, null, 2) + "\n");
console.log(`wrote ${out.length} cases to ${dest}`);
