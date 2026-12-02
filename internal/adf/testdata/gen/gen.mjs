// Regenerates internal/adf testdata/markdown_golden_md.json from lib/markdown.ts (read-only, jiti fs cache off).
//
//   STACKBOARD_TS=/path/to/StackBoard node internal/adf/testdata/gen/gen.mjs
import { writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to the TypeScript host checkout");
const here = dirname(fileURLToPath(import.meta.url));
const { createJiti } = await import(join(TS, "node_modules/jiti/lib/jiti.mjs"));
const jiti = createJiti(join(TS, "lib/"), { fsCache: false, moduleCache: true, interopDefault: true });
const { markdownToAdf } = await jiti.import(join(TS, "lib/markdown.ts"));

const cases = [
  "",
  "plain",
  "# Title\n\nA paragraph\nthat wraps.\n\n- one\n- [two](https://example.invalid/2)\n* three",
  "## Sub  heading\nsee [docs](https://example.invalid) and [more](https://example.invalid/m) here",
  "```go\nfunc main() {\n    fmt.Println(1)\n}\n```\nafter",
  "```\n```",
  "```\nunterminated\n  indented",
  "| a | b |\n|---|:-:|\n| 1 | [x](https://example.invalid/x) |\n| 2 |",
  "| not | a table |\n| still not |",
  "- a\nparagraph after bullet\n\n#nospace\n###three",
  "[]() \n\r\n - nbsp bullet\n- 　ideographic",
  "| x |  \n| - |",
];
writeFileSync(join(here, "..", "markdown_golden_md.json"), JSON.stringify(cases.map((md) => ({ md, adf: markdownToAdf(md) })), null, 1) + "\n");
