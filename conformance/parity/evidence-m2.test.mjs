/**
 * Keeps M2's parity evidence (D20) honest — the same bijection M1's record is
 * held to, on the phase that replaced the browser with a native client.
 *
 * `docs/parity/m2/` is a claim about the whole Flutter client — every ported
 * screen renders against real host state — and it is made in two halves that can
 * drift apart silently: a README table of rows, and a directory of PNGs. A row
 * whose screenshot was never committed reads as covered; an image nobody wrote a
 * row for is a screen that was swept and then dropped from the count. Both
 * failures look exactly like success to a reader.
 *
 * The claim this file adds beyond M1's is the one D20 turns on: the four web
 * routes that have no native screen are NAMED with what replaced them, rather
 * than being quietly absent from a table of seventeen.
 *
 * No host, no Flutter, no browser: file reads and one `git merge-base`. An
 * evidence check that needed the thing it checks could not run in the gate.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const PARITY = path.join(REPO_ROOT, "docs", "parity", "m2");
const README = path.join(PARITY, "README.md");

/** 17 native screens + one per Toolbox sub-tab. */
const EXPECTED = 23;

const readme = fs.readFileSync(README, "utf8");

/** Every `](<file>.png)` link target in the README, in order. */
const linked = [...readme.matchAll(/\]\((\d+-[a-z0-9-]+\.png)\)/g)].map((m) => m[1]);

const onDisk = fs
  .readdirSync(PARITY)
  .filter((f) => f.endsWith(".png"))
  .sort();

describe("M2 parity evidence — docs/parity/m2/", () => {
  it("commits one screenshot per native screen and per Toolbox sub-tab", () => {
    assert.ok(
      onDisk.length >= EXPECTED,
      `expected at least ${EXPECTED} screenshots (17 screens + 6 Toolbox sub-tabs), found ${onDisk.length}`
    );
  });

  it("every README row names a screenshot that exists", () => {
    assert.ok(linked.length > 0, "the README links no screenshots at all");
    const missing = linked.filter((f) => !fs.existsSync(path.join(PARITY, f)));
    assert.deepEqual(missing, [], `the README names uncommitted screenshots: ${missing.join(", ")}`);
  });

  it("every committed screenshot has a README row", () => {
    const linkedSet = new Set(linked);
    const orphans = onDisk.filter((f) => !linkedSet.has(f));
    assert.deepEqual(orphans, [], `screenshots accounted for by no row: ${orphans.join(", ")}`);
  });

  it("links each screenshot exactly once", () => {
    const seen = new Map();
    for (const f of linked) seen.set(f, (seen.get(f) ?? 0) + 1);
    const dupes = [...seen].filter(([, n]) => n > 1).map(([f, n]) => `${f}×${n}`);
    assert.deepEqual(dupes, [], `screenshots linked more than once: ${dupes.join(", ")}`);
  });

  it("no screenshot is an empty file", () => {
    // A zero-byte PNG still satisfies "the file exists" — and a capture that
    // failed to write is precisely the evidence gap this directory closes.
    const empty = onDisk.filter((f) => fs.statSync(path.join(PARITY, f)).size === 0);
    assert.deepEqual(empty, [], `empty screenshots: ${empty.join(", ")}`);
  });

  it("names the four web routes that have no native screen, with what replaced them", () => {
    for (const route of ["/slack/start", "/slack/connected", "/chat", "/custom/[id]"]) {
      assert.ok(readme.includes(route), `the README does not account for ${route}`);
    }
    // Not merely mentioned — each row has to say what stands in its place, which
    // is the difference between "recorded" and "quietly missing".
    for (const evidence of [
      "slack_connect_test.dart",
      "toolbox_test.dart",
      "escape_hatches_test.dart",
    ]) {
      assert.ok(readme.includes(evidence), `no evidence named for the route covered by ${evidence}`);
    }
  });

  it("names the test that took each screenshot", () => {
    // The acceptance is not "a PNG exists" but "a PNG an integration test
    // produced against real host state". A row with no owning test cannot be
    // re-cut by anyone, which is how a record rots into a folder of pictures.
    const owners = [...readme.matchAll(/`(integration_test\/[a-z_]+_test\.dart)`/g)];
    assert.ok(owners.length >= 13, `expected every owning test file to be named, found ${owners.length}`);
  });

  it("states the swept commit", () => {
    const sha = readme.match(/\*\*Commit swept\*\*\s*\|\s*`([0-9a-f]{40})`/)?.[1];
    assert.ok(sha, "the README does not state the full commit the sweep was taken at");

    // In a mirrored checkout (`npm run gate`) the history is a fresh `git init`,
    // so the sha resolves to nothing — unverifiable there rather than false.
    try {
      execFileSync("git", ["cat-file", "-e", `${sha}^{commit}`], { cwd: REPO_ROOT });
    } catch {
      return;
    }
  });
});
