/**
 * Keeps M1's parity evidence (D8) honest.
 *
 * `docs/parity/m1/` is a claim about the whole product — every route renders on
 * a v2-only host — and it is made in two halves that can drift apart silently:
 * a README table of rows, and a directory of PNGs. Either half can rot without
 * anyone noticing. A row whose screenshot was never committed reads as covered;
 * an image nobody wrote a row for is a route that was swept and then dropped
 * from the count. Both failures look exactly like success to a reader.
 *
 * So this asserts the two halves are a bijection, plus the provenance the
 * acceptance turns on: the commit the sweep was taken at, and that it is at or
 * after M1-F22's merge (before that, the superseded routes still existed and
 * "a v2-only host" would be false).
 *
 * No host, no browser, no network — file reads plus one `git merge-base`. That
 * is deliberate: an evidence check that needed the thing it checks could not
 * run in the gate.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const PARITY = path.join(REPO_ROOT, "docs", "parity", "m1");
const README = path.join(PARITY, "README.md");

/** M1-F22 — the commit that deleted the superseded routes. */
const F22 = "2d9e6e9";

const readme = fs.readFileSync(README, "utf8");

/** Every `](<file>.png)` link target in the README, in order. */
const linked = [...readme.matchAll(/\]\((\d+-[a-z0-9-]+\.png)\)/g)].map((m) => m[1]);

/** Every PNG actually committed in the directory. */
const onDisk = fs
  .readdirSync(PARITY)
  .filter((f) => f.endsWith(".png"))
  .sort();

describe("M1 parity evidence — docs/parity/m1/", () => {
  it("names at least the 21 routes plus one shot per Toolbox sub-tab", () => {
    // 21 routes + 6 Toolbox sub-tabs. Pinned as a floor, not an equality, so
    // adding a screen widens the evidence without editing this number down.
    assert.ok(
      onDisk.length >= 27,
      `expected at least 27 screenshots (21 routes + 6 Toolbox sub-tabs), found ${onDisk.length}`
    );
  });

  it("every README row names a screenshot that exists", () => {
    assert.ok(linked.length > 0, "the README links no screenshots at all");
    const missing = linked.filter((f) => !fs.existsSync(path.join(PARITY, f)));
    assert.deepEqual(
      missing,
      [],
      `the README names screenshots that are not committed: ${missing.join(", ")}`
    );
  });

  it("every committed screenshot has a README row", () => {
    const linkedSet = new Set(linked);
    const orphans = onDisk.filter((f) => !linkedSet.has(f));
    assert.deepEqual(
      orphans,
      [],
      `these screenshots are committed but accounted for by no README row: ${orphans.join(", ")}`
    );
  });

  it("links each screenshot exactly once", () => {
    const seen = new Map();
    for (const f of linked) seen.set(f, (seen.get(f) ?? 0) + 1);
    const dupes = [...seen].filter(([, n]) => n > 1).map(([f, n]) => `${f}×${n}`);
    assert.deepEqual(dupes, [], `screenshots linked more than once: ${dupes.join(", ")}`);
  });

  it("no screenshot is an empty file", () => {
    // A zero-byte PNG still satisfies "the file exists" — and a screenshot that
    // failed to write is precisely the evidence gap this directory exists to close.
    const empty = onDisk.filter((f) => fs.statSync(path.join(PARITY, f)).size === 0);
    assert.deepEqual(empty, [], `these screenshots are empty files: ${empty.join(", ")}`);
  });

  it("records the four redirect routes as redirects, not as missing routes", () => {
    for (const route of ["/chat", "/status", "/todos", "/states"]) {
      assert.ok(
        readme.includes(route),
        `the README does not account for the redirect route ${route}`
      );
    }
    assert.match(
      readme,
      /redirect confirmed/,
      "the README does not record that the redirects were actually followed"
    );
  });

  it("states the swept commit, and it is at or after M1-F22", () => {
    const sha = readme.match(/\*\*Commit swept\*\*\s*\|\s*`([0-9a-f]{40})`/)?.[1];
    assert.ok(sha, "the README does not state the full commit the sweep was taken at");

    const git = (...args) =>
      execFileSync("git", args, { cwd: REPO_ROOT, encoding: "utf8" }).trim();

    // In a mirrored checkout (`npm run gate`) the history is a fresh `git init`,
    // so there is nothing to resolve against — the claim is unverifiable there
    // rather than false, and asserting it would fail the gate for the wrong reason.
    let known = true;
    try {
      git("cat-file", "-e", `${sha}^{commit}`);
      git("cat-file", "-e", `${F22}^{commit}`);
    } catch {
      known = false;
    }
    if (!known) return;

    assert.doesNotThrow(
      () => git("merge-base", "--is-ancestor", F22, sha),
      `the swept commit ${sha.slice(0, 9)} is not at or after M1-F22 (${F22}), ` +
        "so the superseded routes were not yet deleted when the sweep ran"
    );
  });
});
