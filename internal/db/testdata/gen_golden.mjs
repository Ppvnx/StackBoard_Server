// Regenerates the TypeScript host's golden databases that internal/db's tests compare against:
//
//   STACKBOARD_TS_ROOT=<a StackBoard checkout> node gen_golden.mjs [out-dir]
//
// Node >= 22.18 (it loads lib/db.ts with type stripping). Read-only against the checkout: every
// database it touches is in a fresh temp dir, and each host boot runs with STACKBOARD_DB and HOME
// pointed there. Writes <name>.sqlite.gz into out-dir (default: next to this script):
//   fresh          — one boot on an empty file
//   <fixture>.bootN — <fixture>.sql, then N boots (each a separate process, i.e. a cold start:
//                    migrateSchema + the agent_run/manager_run sweep)
import { execFileSync } from "node:child_process";
import { copyFileSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { gzipSync } from "node:zlib";

const root = process.env.STACKBOARD_TS_ROOT;
if (!root) throw new Error("set STACKBOARD_TS_ROOT to a StackBoard checkout");
const here = dirname(fileURLToPath(import.meta.url));
const out = process.argv[2] ?? here;
const Database = createRequire(join(root, "package.json"))("better-sqlite3");
const tmp = mkdtempSync(join(tmpdir(), "sb-db-golden-"));

function boot(file) {
  const script = `const m = await import(${JSON.stringify(join(root, "lib", "db.ts"))}); m.getDb().close();`;
  execFileSync(process.execPath, ["--no-warnings", "--input-type=module", "-e", script], {
    env: { ...process.env, STACKBOARD_DB: file, HOME: tmp },
    stdio: ["ignore", "inherit", "inherit"],
  });
}

// The one comment the Go DDL words differently (see internal/db/ddl.go): rewritten in a copy, so the
// next boot still runs on exactly what the TS host left.
function save(file, name) {
  const copy = join(tmp, "save.sqlite");
  copyFileSync(file, copy);
  const db = new Database(copy);
  db.unsafeMode(true);
  const { sql } = db.prepare(`SELECT sql FROM sqlite_master WHERE type='table' AND name='fcm_device'`).get();
  const label = /(-- Human label for the devices list, e\.g\. )"[^"]*"/;
  if (!label.test(sql)) throw new Error("fcm_device label comment moved: update gen_golden.mjs and ddl.go");
  const version = db.pragma("schema_version", { simple: true });
  db.pragma("writable_schema = ON");
  db.prepare(`UPDATE sqlite_master SET sql = ? WHERE type='table' AND name='fcm_device'`).run(sql.replace(label, '$1"My iPhone"'));
  db.pragma("writable_schema = OFF");
  db.pragma(`schema_version = ${version + 1}`);
  db.close();
  writeFileSync(join(out, `${name}.sqlite.gz`), gzipSync(readFileSync(copy), { level: 9 }));
}

try {
  const fresh = join(tmp, "fresh.sqlite");
  boot(fresh);
  save(fresh, "fresh");
  for (const name of ["legacy", "ancient"]) {
    const file = join(tmp, `${name}.sqlite`);
    const db = new Database(file);
    db.exec(readFileSync(join(here, `${name}.sql`), "utf8"));
    db.close();
    for (const n of [1, 2]) {
      boot(file);
      save(file, `${name}.boot${n}`);
    }
  }
} finally {
  rmSync(tmp, { recursive: true, force: true });
}
