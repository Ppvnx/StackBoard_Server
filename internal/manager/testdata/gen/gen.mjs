// Regenerates internal/manager's golden output (testdata/golden.json) from the TypeScript host.
//
//   STACKBOARD_TS=/path/to/StackBoard node internal/manager/testdata/gen/gen.mjs
//
// Read-only against the TS checkout: modules load through its own jiti with the fs cache OFF, and
// HOME, the DB and settings are temp paths.
import { copyFileSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to the TypeScript host checkout");
const here = dirname(fileURLToPath(import.meta.url));
const tmp = mkdtempSync(join(tmpdir(), "sb-manager-gen-"));
process.env.HOME = tmp;
process.env.STACKBOARD_SETTINGS = join(tmp, "settings.json");
process.env.STACKBOARD_DB = join(tmp, "db.sqlite");
const { createJiti } = await import(join(TS, "node_modules/jiti/lib/jiti.mjs"));
const jiti = createJiti(join(TS, "lib/"), { fsCache: false, moduleCache: true, interopDefault: true, alias: { "@/": join(TS, "/") } });
const { readManagerRun } = await jiti.import(join(TS, "lib/manager_runs.ts"));

const SESSION = "0f9f4f8e-1c2b-4a3d-8e7f-000000000f11";
const cwd = join(tmp, ".stackboard", "manager-cwd");
const dir = join(tmp, ".claude", "projects", cwd.replace(/[/.]/g, "-"));
mkdirSync(dir, { recursive: true });
copyFileSync(join(here, "..", "transcript.jsonl"), join(dir, `${SESSION}.jsonl`));
const out = { session: SESSION, run: readManagerRun(SESSION) };
writeFileSync(join(here, "..", "golden.json"), JSON.stringify(out, null, 2) + "\n");
rmSync(tmp, { recursive: true, force: true });
