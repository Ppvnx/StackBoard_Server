/**
 * The completeness gate (M0-F17, D14 + the second half of D6).
 *
 * M0-F6's `conventions.test.mjs` walks the LEGACY tree and asks "does the
 * coverage table know about this route?". This file walks the same ground from
 * the other end and asks the two questions that only matter once the resource
 * cards have landed:
 *
 *   1. Contract coverage — is every `app/api/v2/**\/route.ts` actually
 *      requested by a committed test? A v2 route nobody exercises has never
 *      had its response validated against its declared schema by anything but
 *      the compiler, and the route wrapper's 500-on-mismatch only fires when
 *      someone calls the route.
 *   2. Row resolution — is every promise in `docs/api_v2.md` cashed? A row
 *      still marked `planned`, or naming a v2 path with no route file behind
 *      it, is an endpoint M1 or M2 would discover missing at the worst
 *      possible moment.
 *
 * Both are STATIC — they read files, boot no host and touch no network.
 *
 * On what (1) does and does not prove: it establishes that a live request
 * reaches every v2 route from the suite, which is what makes the wrapper's
 * response-schema check reachable at all. It cannot tell a 200 from a 404 by
 * reading source, so the per-group files carry that half — and they do: a 2xx
 * from a v2 route IS the schema assertion, because the wrapper parses every
 * payload against the declared schema before shipping it and answers 500 when
 * it misses. This check exists so a route cannot skip that gauntlet entirely by
 * having no caller at all.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const V2_DIR = path.join(REPO_ROOT, "app", "api", "v2");
const TEST_DIR = path.join(REPO_ROOT, "test");
const DOC = path.join(REPO_ROOT, "docs", "api_v2.md");
const DOC_DIR = path.join(REPO_ROOT, "docs", "api_v2");

// ── the v2 tree ───────────────────────────────────────────────────────────

/** Every v2 route, as its URL path relative to `/api/v2/` (`tasks/[id]/ci`). */
function v2Routes(dir = V2_DIR) {
  const out = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...v2Routes(full));
    else if (entry.name === "route.ts") {
      out.push(path.relative(V2_DIR, path.dirname(full)).split(path.sep).join("/"));
    }
  }
  return out.sort();
}

/** Every `*.test.mjs` under test/, recursively. */
function testFiles(dir = TEST_DIR) {
  const out = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...testFiles(full));
    else if (entry.name.endsWith(".test.mjs")) out.push(full);
  }
  return out.sort();
}

/**
 * Every `/api/v2/...` path a test file requests, normalised to segments.
 *
 * A `${…}` interpolation becomes `*`: the tests build ids and, in a few places,
 * whole sub-paths from a loop over a literal array (`for (const kind of
 * ["design", "mission"])`). Resolving those statically would mean evaluating
 * the test file, so `*` matches ANY single segment — an over-broad match here
 * costs a false pass on a sibling of a route that IS tested, never a false
 * failure, and the check is about "nothing is orphaned", not about counting.
 */
function pathsIn(source) {
  const out = [];
  for (const m of source.matchAll(/\/api\/v2\/[^`"'\s)]*/g)) {
    const p = m[0]
      .replace(/\$\{[^}]*\}/g, "*")
      .split("?")[0]
      .slice("/api/v2/".length)
      .replace(/\/+$/, "");
    if (p) out.push(p);
  }
  return out;
}

function requestedPaths(files) {
  const out = new Set();
  for (const file of files) for (const p of pathsIn(fs.readFileSync(file, "utf8"))) out.add(p);
  return [...out].sort();
}

/** Does a requested path address this route? `[id]` and `*` each eat one segment. */
function addresses(routeSegments, requestSegments) {
  if (routeSegments.length !== requestSegments.length) return false;
  return routeSegments.every(
    (seg, i) => requestSegments[i] === "*" || /^\[.*\]$/.test(seg) || seg === requestSegments[i]
  );
}

describe("api/v2 contract coverage", () => {
  const routes = v2Routes();
  // This file's own inline samples are not requests — exclude it, or the check
  // starts feeding itself.
  const requested = requestedPaths(
    testFiles().filter((f) => f !== fileURLToPath(import.meta.url))
  ).map((p) => p.split("/"));

  it("finds the v2 tree", () => {
    assert.ok(routes.length > 100, `expected the shipped v2 surface, found ${routes.length} routes`);
  });

  it("has a test requesting every v2 route", () => {
    const orphaned = routes.filter((r) => !requested.some((req) => addresses(r.split("/"), req)));
    assert.deepEqual(
      orphaned,
      [],
      `${orphaned.length} v2 route(s) are never requested by any test — their live response has ` +
        `never been validated against its declared schema.\n` +
        `Add an assertion to the group's file under test/api-v2/:\n` +
        orphaned.map((r) => `  app/api/v2/${r}/route.ts`).join("\n")
    );
  });
});

// ── the doc's promises ────────────────────────────────────────────────────

/** Markdown table rows, as trimmed cell arrays. */
function tableRows(markdown) {
  return markdown
    .split("\n")
    .filter((line) => line.startsWith("|"))
    .map((line) => line.split("|").slice(1, -1).map((c) => c.trim()));
}

/** The coverage table's rows: first cell is a backticked `…/route.ts`. */
const coverageRows = (rows) => rows.filter((cells) => /^`.+route\.ts`$/.test(cells[0] ?? ""));

/** The resource-docs table's rows: `| group | doc link | card | status |`. The
 *  card is an M0 one, or `post-M3` for a group that landed after the mission. */
const docRows = (rows) =>
  rows.filter((cells) => cells.length === 4 && /^(M0-F\d+|post-M\d+)/.test(cells[2] ?? ""));

/** A row that has not been resolved to something real yet. */
const UNRESOLVED = /\b(planned|TBD|TODO)\b/i;

describe("api/v2 coverage-table resolution", () => {
  const markdown = fs.readFileSync(DOC, "utf8");
  const rows = coverageRows(tableRows(markdown));
  const routes = new Set(
    // `{id}` in the doc is `[id]` in the tree — compare with both erased.
    v2Routes().map((r) => r.split("/").map((s) => (/^\[.*\]$/.test(s) ? "{}" : s)).join("/"))
  );

  it("finds the coverage table", () => {
    assert.ok(rows.length > 100, `expected one row per legacy route, found ${rows.length}`);
  });

  it("has no row still marked planned", () => {
    const unresolved = rows.filter((cells) => UNRESOLVED.test(cells[2] ?? "")).map((c) => c[0]);
    assert.deepEqual(
      unresolved,
      [],
      `coverage row(s) still promise a v2 path instead of naming a shipped one:\n` +
        unresolved.map((r) => `  ${r}`).join("\n")
    );
  });

  it("resolves every retired row to a v2 route that exists", () => {
    // A RETAINED row names the caller that keeps the route alive, and a REMOVED
    // row was deleted with the React UI (superseded by the terminal WebSocket,
    // or web-push, which has no v2 successor) — both legitimately name no v2
    // path. Everything else was retired in M1 and must name the path that
    // superseded it.
    const missing = [];
    for (const cells of rows) {
      const v2cell = cells[2] ?? "";
      if (/\*\*retained\*\*/i.test(v2cell) || /\*\*removed post-M1\*\*/i.test(v2cell)) continue;
      const paths = [...v2cell.matchAll(/\/api\/v2\/[A-Za-z0-9_\-/{}]+/g)].map((m) => m[0]);
      if (paths.length === 0) {
        missing.push(`${cells[0]} — names no v2 path and is not marked retained/removed`);
        continue;
      }
      for (const p of paths) {
        const normalised = p
          .slice("/api/v2/".length)
          .replace(/\{[^}]*\}/g, "{}")
          .replace(/\/+$/, "");
        if (!routes.has(normalised)) missing.push(`${cells[0]} — ${p} has no route file`);
      }
    }
    assert.deepEqual(
      missing,
      [],
      `the coverage table promises v2 path(s) that did not ship:\n` +
        missing.map((m) => `  ${m}`).join("\n")
    );
  });

  it("gives every retained row a reason", () => {
    // A "retained" with no prose after it is a row someone gave up on, which is
    // the same hole as `planned` wearing a different word.
    const bare = rows
      .filter((cells) => /\*\*retained\*\*/i.test(cells[2] ?? "") && (cells[2] ?? "").length < 30)
      .map((c) => c[0]);
    assert.deepEqual(bare, [], `retained row(s) with no reason given:\n${bare.join("\n")}`);
  });
});

describe("api/v2 resource docs", () => {
  const rows = docRows(tableRows(fs.readFileSync(DOC, "utf8")));

  it("finds the resource-docs table", () => {
    assert.ok(rows.length >= 11, `expected one row per resource group, found ${rows.length}`);
  });

  it("has no group still marked planned", () => {
    const unresolved = rows.filter((cells) => UNRESOLVED.test(cells[3] ?? "")).map((c) => c[0]);
    assert.deepEqual(
      unresolved,
      [],
      `resource group(s) never shipped their doc:\n${unresolved.map((g) => `  ${g}`).join("\n")}`
    );
  });

  it("names a doc file that is on disk for every group", () => {
    const missing = [];
    for (const cells of rows) {
      const file = /api_v2\/([A-Za-z0-9_-]+\.md)/.exec(cells[1] ?? "")?.[1];
      if (!file) missing.push(`${cells[0]} — no doc file named`);
      else if (!fs.existsSync(path.join(DOC_DIR, file))) missing.push(`${cells[0]} — ${file}`);
    }
    assert.deepEqual(missing, [], `resource-docs row(s) point at nothing:\n${missing.join("\n")}`);
  });

  it("leaves no group doc unlisted", () => {
    const listed = new Set(
      rows.map((cells) => /api_v2\/([A-Za-z0-9_-]+\.md)/.exec(cells[1] ?? "")?.[1]).filter(Boolean)
    );
    const stray = fs.readdirSync(DOC_DIR).filter((f) => f.endsWith(".md") && !listed.has(f));
    assert.deepEqual(
      stray,
      [],
      `doc file(s) under docs/api_v2/ with no row in the resource-docs table: ${stray.join(", ")}`
    );
  });
});

// ── the checks, checked ───────────────────────────────────────────────────

/** Same reasoning as conventions.test.mjs: a matcher that quietly stops
 *  matching is a check that quietly stops checking. */
describe("the checks themselves", () => {
  it("matches a route against a request, param segments included", () => {
    assert.ok(addresses(["tasks", "[id]", "ci"], ["tasks", "42", "ci"]));
    assert.ok(addresses(["tasks", "[id]", "ci"], ["tasks", "*", "ci"]));
    assert.ok(!addresses(["tasks", "[id]", "ci"], ["tasks", "42", "diff"]), "a sibling is not a match");
    assert.ok(!addresses(["tasks", "[id]"], ["tasks", "42", "ci"]), "depth has to agree");
    assert.ok(!addresses(["runs", "restart-all"], ["runs", "12"]), "a literal segment is literal");
  });

  it("reads request paths out of test source, template ids and all", () => {
    const sample = [
      "const r = await api(`/api/v2/tasks/${task.id}/queue`);",
      "await fetch(`${BASE_URL}/api/v2/runs?status=running`);",
      "await v2(`/api/v2/projects/${p.id}/${kind}`, { method: 'POST' });",
      "assert.equal((await api('/api/v2/version')).behind, 0);",
    ].join("\n");
    assert.deepEqual(pathsIn(sample), [
      "tasks/*/queue",
      "runs",
      "projects/*/*",
      "version",
    ]);
  });

  it("spots an unresolved row and spares a resolved one", () => {
    assert.ok(UNRESOLVED.test("planned"));
    assert.ok(UNRESOLVED.test("TBD"));
    assert.ok(!UNRESOLVED.test("**shipped**"));
    assert.ok(!UNRESOLVED.test("`GET` `/api/v2/tasks`"), "a real path is not a plan");
  });

  it("tells the two doc tables apart", () => {
    const doc = [
      "| Route file | Methods | v2 | Group |",
      "| --- | --- | --- | --- |",
      "| `tasks/route.ts` | GET POST | **retired in M1** → `GET` `/api/v2/tasks` | tasks |",
      "| Group | Doc | Card | Status |",
      "| version | [version](./api_v2/version.md) | M0-F6 | **shipped** |",
    ].join("\n");
    const rows = tableRows(doc);
    assert.deepEqual(coverageRows(rows).map((c) => c[0]), ["`tasks/route.ts`"]);
    assert.deepEqual(docRows(rows).map((c) => c[0]), ["version"]);
  });
});
