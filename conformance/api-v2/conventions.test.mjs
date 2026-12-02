/**
 * The two mechanical checks that keep the /api/v2 surface honest (M0-F6, D6).
 *
 * Both are STATIC — they read files, boot no host and touch no network — so
 * they stay fast and deterministic as ten resource cards land in parallel.
 *
 *   1. Route coverage — every app/api/**\/route.ts outside app/api/v2/ has a
 *      row in docs/api_v2.md's coverage table, so the table cannot silently
 *      fall behind the tree. Since M1-F22 every row also declares a FATE —
 *      "retired in M1" or "retained — <reason>" — and the tree is checked
 *      against it in both directions.
 *   2. Presentation   — no schema under lib/api_v2/schemas/ carries a field
 *      named for how it is displayed, or a pre-formatted date/duration string.
 *
 * The schemas are read as TEXT rather than imported: `lib/` is TypeScript and
 * the repo supports even-major Node from 20, where type stripping does not
 * exist. A regex over field declarations is the portable way to walk them.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const API_DIR = path.join(REPO_ROOT, "app", "api");
const SCHEMA_DIR = path.join(REPO_ROOT, "lib", "api_v2", "schemas");
const DOC = path.join(REPO_ROOT, "docs", "api_v2.md");

// ── check 1: route coverage ───────────────────────────────────────────────

/** Every `route.ts` under app/api/, as a path relative to it. */
function routeFiles(dir = API_DIR) {
  const out = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...routeFiles(full));
    else if (entry.name === "route.ts") out.push(path.relative(API_DIR, full));
  }
  // Routes under app/api/v2/ are what the table maps TO, not rows in it.
  return out.filter((f) => !f.split(path.sep).includes("v2")).sort();
}

/**
 * The coverage table's rows, as `{ path, fate }`. A coverage row is any markdown
 * table row whose FIRST cell is a backticked path ending in `/route.ts` — which
 * is specific enough that prose elsewhere in the doc cannot fake one.
 *
 * `fate` is read out of the THIRD cell, which M1-F22 made a closed vocabulary:
 * `**retired in M1**` for a route that is gone, `**retained**` for one that is
 * still mounted because a caller outside the React UI reaches it. A row that
 * says neither is a row nobody has resolved.
 */
function coverageRows(markdown) {
  const rows = [];
  for (const line of markdown.split("\n")) {
    if (!line.startsWith("|")) continue;
    const cells = line.split("|");
    const match = /^`(.+route\.ts)`$/.exec(cells[1]?.trim() ?? "");
    if (!match) continue;
    const verdict = (cells[3] ?? "").trim();
    const fate = verdict.startsWith("**retired in M1**")
      ? "retired"
      : verdict.startsWith("**retained**")
        ? "retained"
        : verdict.startsWith("**removed post-M1**")
          ? "removed"
          : null;
    rows.push({ path: match[1], fate });
  }
  return rows;
}

describe("api/v2 route coverage", () => {
  const files = routeFiles();
  const rows = coverageRows(fs.readFileSync(DOC, "utf8"));
  const covered = rows.map((r) => r.path);

  it("finds route files to check", () => {
    // M1-F22 retired 110 of M0's 149 legacy routes; what is left is the machine
    // interfaces and the terminal transport. The floor is a walker guard, not a
    // count — the retired/retained checks below are what pin the actual set.
    assert.ok(files.length > 20, `expected the retained route tree, found ${files.length} files`);
  });

  it("has a coverage-table row for every app/api route file", () => {
    const rows = new Set(covered);
    const missing = files.filter((f) => !rows.has(f));
    assert.deepEqual(
      missing,
      [],
      `${missing.length} route file(s) have no row in docs/api_v2.md's coverage table.\n` +
        `Add one giving its fate — "**retired in M1**" plus the v2 path, or "**retained**" ` +
        `plus the caller that keeps it alive:\n` +
        missing.map((f) => `  ${f}`).join("\n")
    );
  });

  it("lists every row exactly once", () => {
    const seen = new Set();
    const dupes = covered.filter((r) => (seen.has(r) ? true : (seen.add(r), false)));
    assert.deepEqual(dupes, [], `duplicate coverage rows: ${dupes.join(", ")}`);
  });

  it("gives every row a fate — retired in M1, retained, or removed post-M1", () => {
    const unresolved = rows.filter((r) => r.fate === null).map((r) => r.path);
    assert.deepEqual(
      unresolved,
      [],
      `${unresolved.length} coverage row(s) declare none of "**retired in M1**", ` +
        `"**retained** — <reason>" or "**removed post-M1** — <reason>":\n` +
        unresolved.map((f) => `  ${f}`).join("\n")
    );
  });

  it("has the file for every RETAINED row still in the tree", () => {
    const tree = new Set(files);
    const missing = rows.filter((r) => r.fate === "retained" && !tree.has(r.path)).map((r) => r.path);
    assert.deepEqual(
      missing,
      [],
      `docs/api_v2.md calls these routes retained, but the files are gone:\n` +
        missing.map((f) => `  ${f}`).join("\n")
    );
  });

  it("has no file left for a RETIRED or REMOVED row", () => {
    // Both fates mean "gone": retired in M1's client migration, or removed with
    // the React UI post-mission. A file that still exists contradicts either.
    const tree = new Set(files);
    const alive = rows
      .filter((r) => (r.fate === "retired" || r.fate === "removed") && tree.has(r.path))
      .map((r) => r.path);
    assert.deepEqual(
      alive,
      [],
      `docs/api_v2.md calls these routes retired/removed, but they are still mounted:\n` +
        alive.map((f) => `  ${f}`).join("\n")
    );
  });
});

// ── check 2: presentation ─────────────────────────────────────────────────

/**
 * Field names that describe how a value is DISPLAYED rather than what it is.
 *
 * `label` is deliberately absent: it names real user- and GitHub-authored
 * domain values (`terminal.label`, `task.github_label`, PR labels, launcher and
 * custom-tab labels), and banning it would force renaming real domain fields to
 * satisfy a heuristic. Recorded in docs/api_v2.md § The `label` exclusion.
 */
const PRESENTATION = /display|formatted|_html|_text/i;

/** Field names that hold a moment or a span of time. */
const TEMPORAL =
  /(^|_)(at|ts|time|timestamp|date|datetime|duration|elapsed|age|uptime|eta|created|updated|started|finished|expires|deadline)($|_)/i;

/**
 * A temporal field is only a PROBLEM when it is a string — that is what "a
 * pre-formatted date" means. Keying on the type rather than on an allow-list of
 * good types is what lets TEMPORAL stay broad without false-positiving a
 * `created: z.boolean()` or a `duration_ms: z.number()`.
 */
const STRING_TYPED = /z\.string\(/;

/** ISO-8601 is the one permitted string form, for a value passed through from
 *  an external system that already emits it that way. */
const ISO_8601 = /z\.iso\.|\.datetime\(/;

/**
 * A recurring local time-of-day ("07:00"), not an instant — the second
 * deliberate exclusion, for the same reason as `label`: it is a real domain
 * value, and epoch-ms or ISO-8601 would be actively WRONG for it. "Warm at
 * 07:00 every weekday" names a wall-clock time in the user's own timezone; the
 * moment it denotes differs every day and across DST, so there is no instant to
 * encode. Morning Warm's routines are the case in hand.
 *
 * Deliberately keyed on the HH:MM validator in the expression, NOT on the field
 * name: an exclusion by name would let any `z.string()` called `time` through,
 * which is the hole this check exists to close. A field only earns the
 * exclusion by PROVING it is a clock time. Recorded in
 * docs/api_v2.md § The clock-time exclusion.
 */
const CLOCK_TIME = /\(\[01\]\?\\d\|2\[0-3\]\)/;

/** The presentation rule for temporal fields, in one place. */
const isFormattedDate = (name, expr) =>
  TEMPORAL.test(name) &&
  STRING_TYPED.test(expr) &&
  !ISO_8601.test(expr) &&
  !CLOCK_TIME.test(expr);

/**
 * Field declarations in a schema file. Anchors on `name:` followed by a zod
 * expression or another schema identifier, which is what every field in a
 * `z.object({ ... })` looks like and which prose, comments and option bags
 * (`{ message: "..." }`) do not.
 */
function fields(source) {
  const out = [];
  for (const [i, raw] of source.split("\n").entries()) {
    const line = raw.trim();
    if (!line || line.startsWith("//") || line.startsWith("*") || line.startsWith("/*")) continue;
    const match = /^["']?([A-Za-z_$][\w$]*)["']?\s*:\s*(?:z\.|[A-Za-z_$][\w$]*\s*[.(,])/.exec(line);
    if (!match) continue;
    out.push({ name: match[1], line: i + 1, expr: line });
  }
  return out;
}

describe("api/v2 presentation", () => {
  const files = fs
    .readdirSync(SCHEMA_DIR)
    .filter((f) => f.endsWith(".ts"))
    .sort();

  it("finds schema files to check", () => {
    assert.ok(files.length > 0, `no schemas under ${SCHEMA_DIR} — did the glob layout move?`);
  });

  it("has no field named for how it is displayed", () => {
    const bad = [];
    for (const file of files) {
      const source = fs.readFileSync(path.join(SCHEMA_DIR, file), "utf8");
      for (const f of fields(source)) {
        if (PRESENTATION.test(f.name)) bad.push(`${file}:${f.line} — ${f.name}`);
      }
    }
    assert.deepEqual(
      bad,
      [],
      `field name(s) match /${PRESENTATION.source}/ — the server returns facts, not presentation:\n` +
        bad.map((b) => `  ${b}`).join("\n")
    );
  });

  it("has no pre-formatted date or duration string", () => {
    const bad = [];
    for (const file of files) {
      const source = fs.readFileSync(path.join(SCHEMA_DIR, file), "utf8");
      for (const f of fields(source)) {
        if (isFormattedDate(f.name, f.expr)) bad.push(`${file}:${f.line} — ${f.name}: ${f.expr}`);
      }
    }
    assert.deepEqual(
      bad,
      [],
      `temporal field(s) are not epoch milliseconds or ISO-8601 ` +
        `(use the epochMs primitive, or z.iso.datetime() for a passed-through external string):\n` +
        bad.map((b) => `  ${b}`).join("\n")
    );
  });
});

// ── the checks, checked ───────────────────────────────────────────────────

/**
 * Both checks above are regex-driven, and a regex that quietly stops matching
 * is a check that quietly stops checking. These pin the behaviour against
 * inline samples — including the `label` exclusion, which is the one call a
 * later card is most likely to "fix" by widening the pattern.
 */
describe("the checks themselves", () => {
  it("extracts schema fields, and only fields", () => {
    const sample = [
      "import { z } from 'zod';",
      "/** doc comment */",
      "// behind: z.string() — a commented-out field is not a field",
      "export const s = z.object({",
      "  behind: z.number().int(),",
      "  upstream: z.string().min(1),",
      "  nested: taskSchema,",
      "}).refine((v) => v.behind >= 0, { message: 'must not be negative' });",
    ].join("\n");
    assert.deepEqual(
      fields(sample).map((f) => f.name),
      ["behind", "upstream", "nested"],
      "comments and the refine() option bag must not read as fields"
    );
  });

  it("flags display-shaped names and spares real `label` fields", () => {
    for (const name of ["display_name", "formatted_at", "body_html", "summary_text", "displayName"]) {
      assert.ok(PRESENTATION.test(name), `${name} should be flagged as presentation`);
    }
    for (const name of ["label", "github_label", "labels", "text_channel_id"]) {
      assert.ok(!PRESENTATION.test(name), `${name} is a domain value and must not be flagged`);
    }
  });

  it("flags a timestamp typed as a plain string, and accepts the real forms", () => {
    const f = isFormattedDate;
    assert.ok(f("created_at", "created_at: z.string(),"), "a string timestamp must be flagged");
    assert.ok(f("elapsed", "elapsed: z.string(),"), "a duration string must be flagged");
    assert.ok(f("updated_at", "updated_at: z.string().nullable(),"), "nullable does not excuse it");

    assert.ok(!f("created_at", "created_at: epochMs,"), "the epochMs primitive is the norm");
    assert.ok(!f("checked_at", "checked_at: z.number().int(),"), "epoch ms is allowed inline");
    assert.ok(!f("fetched_at", "fetched_at: z.iso.datetime(),"), "ISO-8601 is the permitted string form");
    assert.ok(!f("upstream", "upstream: z.string(),"), "a non-temporal string is fine");

    // Keying on the string TYPE is what keeps a broad name pattern usable.
    assert.ok(!f("created", "created: z.boolean(),"), "a temporal-sounding boolean is not a date");
    assert.ok(!f("duration_ms", "duration_ms: z.number(),"), "a numeric duration is domain data");
    assert.ok(!f("candidate_id", "candidate_id: z.string(),"), "'candidate' is not 'date'");
  });

  it("spares a validated clock time, and only a validated one", () => {
    const f = isFormattedDate;
    const hhmm = String.raw`z.string().regex(/^([01]?\d|2[0-3]):[0-5]\d$/, "expected HH:MM")`;

    // A recurring local time-of-day is domain data — there is no instant to encode.
    assert.ok(!f("time", `time: ${hhmm},`), "an HH:MM-validated clock time is not a formatted date");
    assert.ok(!f("time", `time: ${hhmm}.nullable(),`), "nullable does not lose the exclusion");
    assert.ok(!f("time", `time: ${hhmm}.optional(),`), "optional does not lose the exclusion");

    // The exclusion is earned by the VALIDATOR, never by the name — otherwise it
    // reopens exactly the hole this check exists to close.
    assert.ok(f("time", "time: z.string(),"), "an unvalidated `time` string is still flagged");
    assert.ok(f("time", "time: z.string().nullable(),"), "nullable does not excuse an unvalidated one");
    assert.ok(f("start_time", "start_time: z.string().min(1),"), "another validator is not a clock time");
  });

  it("reads coverage rows from the table, with their fate, and ignores prose", () => {
    const doc = [
      "Some prose mentioning `tasks/route.ts` outside a table.",
      "| Route file | Methods | v2 | Group |",
      "| --- | --- | --- | --- |",
      "| `tasks/route.ts` | GET POST | **retired in M1** → `GET` `/api/v2/tasks` | tasks |",
      "| `mcp/prd/route.ts` | POST | **retained** — MCP interface | — |",
      "| `push/route.ts` | GET | **removed post-M1** — web-push, deleted with the UI | — |",
      "| `nobody/route.ts` | GET | `GET` `/api/v2/nobody` | tasks |",
      "| version | [version](./api_v2/version.md) | M0-F6 | shipped |",
    ].join("\n");
    assert.deepEqual(coverageRows(doc), [
      { path: "tasks/route.ts", fate: "retired" },
      { path: "mcp/prd/route.ts", fate: "retained" },
      { path: "push/route.ts", fate: "removed" },
      // A row that declares none is unresolved, which is a failure upstream.
      { path: "nobody/route.ts", fate: null },
    ]);
  });
});
