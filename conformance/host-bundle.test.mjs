/**
 * M3-F1 (D2) — the two writable-path resolvers, and the bundle manifest.
 *
 * The resolvers are what keep an installed, code-signed `.app` from being
 * written into, so both directions matter and both are asserted here: a repo
 * checkout must resolve EXACTLY what it resolved before this card (the values
 * are written out literally, not read back from the resolver, which would prove
 * nothing), and a bundle — recognised by the `bundle.json` scripts/bundle-host.mjs
 * stages — must resolve out of the tree into `~/.stackboard/`.
 *
 * No network, no spawns, no build: the download and the staging are exercised by
 * the card's `npm run bundle:host` acceptance run, not from the suite.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";
import { certsDir, logsDir } from "../lib/paths.mjs";
import { buildManifest } from "../scripts/bundle-host.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

// Two roots on disk that differ ONLY by the manifest, so the sniff is what the
// assertions below are actually reading.
const TMP = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-paths-"));
const CHECKOUT = path.join(TMP, "checkout");
const BUNDLE = path.join(TMP, "bundle");
fs.mkdirSync(CHECKOUT);
fs.mkdirSync(BUNDLE);
fs.writeFileSync(path.join(BUNDLE, "bundle.json"), "{}");
after(() => fs.rmSync(TMP, { recursive: true, force: true }));

const HOME = "/Users/nobody";

describe("logsDir / certsDir — a checkout is unchanged", () => {
  it("resolves what the replaced expressions resolved", () => {
    // Literal copies of the code that shipped before this card:
    // `join(repoRoot, "logs")` in both supervisors and the CLI, and
    // `join(process.cwd(), "certs", …)` in lib/lanHttps.ts.
    assert.equal(logsDir(CHECKOUT, {}, HOME), path.join(CHECKOUT, "logs"));
    assert.equal(certsDir(CHECKOUT, {}, HOME), path.join(CHECKOUT, "certs"));
  });

  it("holds for the real repo root, which has no bundle.json", () => {
    assert.equal(fs.existsSync(path.join(REPO_ROOT, "bundle.json")), false);
    assert.equal(logsDir(REPO_ROOT, {}, HOME), path.join(REPO_ROOT, "logs"));
    assert.equal(certsDir(REPO_ROOT, {}, HOME), path.join(REPO_ROOT, "certs"));
  });
});

describe("logsDir / certsDir — the override wins", () => {
  it("honours STACKBOARD_LOGS and STACKBOARD_CERTS over both defaults", () => {
    for (const root of [CHECKOUT, BUNDLE]) {
      assert.equal(logsDir(root, { STACKBOARD_LOGS: "/state/logs" }, HOME), "/state/logs");
      assert.equal(certsDir(root, { STACKBOARD_CERTS: "/state/certs" }, HOME), "/state/certs");
    }
  });

  it("keeps the two overrides independent", () => {
    assert.equal(logsDir(BUNDLE, { STACKBOARD_CERTS: "/state/certs" }, HOME), path.join(HOME, ".stackboard", "logs"));
    assert.equal(certsDir(BUNDLE, { STACKBOARD_LOGS: "/state/logs" }, HOME), path.join(HOME, ".stackboard", "certs"));
  });
});

describe("logsDir / certsDir — a bundle never writes into itself", () => {
  it("sends both paths to ~/.stackboard when bundle.json is present", () => {
    assert.equal(logsDir(BUNDLE, {}, HOME), path.join(HOME, ".stackboard", "logs"));
    assert.equal(certsDir(BUNDLE, {}, HOME), path.join(HOME, ".stackboard", "certs"));
  });

  it("puts nothing under the bundle root", () => {
    for (const p of [logsDir(BUNDLE, {}, HOME), certsDir(BUNDLE, {}, HOME)]) {
      assert.equal(p.startsWith(BUNDLE + path.sep), false, `${p} is inside the bundle`);
    }
  });
});

describe("bundle.json", () => {
  const manifest = buildManifest({
    node: "22.22.0",
    platform: "darwin",
    arch: "arm64",
    commit: "0123456789abcdef0123456789abcdef01234567",
    builtAt: "2026-08-26T12:00:00.000Z",
    source: "/src/StackBoard",
  });

  it("names the checkout it was staged from — what `stackboard rebuild` builds", () => {
    assert.equal(manifest.source, "/src/StackBoard");
  });

  it("carries the four facts M3-F2 and M3-F5 read", () => {
    assert.equal(manifest.node, "22.22.0");
    assert.equal(manifest.arch, "arm64");
    assert.equal(manifest.commit, "0123456789abcdef0123456789abcdef01234567");
    assert.equal(manifest.builtAt, "2026-08-26T12:00:00.000Z");
    assert.equal(manifest.platform, "darwin");
  });

  it("names the paths rather than leaving them to be guessed", () => {
    assert.equal(manifest.nodeBin, "bin/StackBoard Server"); // the host's Activity Monitor name
    assert.equal(manifest.entry, "cli/stackboard.mjs");
    // Bundle-relative: a supervisor joins them onto wherever the bundle landed.
    for (const p of [manifest.nodeBin, manifest.entry]) {
      assert.equal(path.isAbsolute(p), false, `${p} must be bundle-relative`);
    }
  });

  it("round-trips through JSON exactly as it is written to disk", () => {
    assert.deepEqual(JSON.parse(JSON.stringify(manifest)), manifest);
    assert.equal(manifest.name, "stackboard-host");
  });

  it("pins a Node the native addons can load — even major, >= 20", () => {
    // `.nvmrc` is the source; the bundler refuses anything else, so assert the
    // pin itself rather than the bundler's copy of it.
    const major = Number(fs.readFileSync(path.join(REPO_ROOT, ".nvmrc"), "utf8").trim());
    assert.equal(Number.isInteger(major), true);
    assert.equal(major % 2, 0, "odd majors break better-sqlite3 and node-pty");
    assert.ok(major >= 20, "the repo requires an even-major LTS >= 20");
  });
});

describe("the staged .next carries the build and nothing else", () => {
  // Shipping `.next/dev` put 1.8 GB of HMR chunks inside StackBoard.app (3.0 GB
  // total) on any machine that had ever run `stackboard start --dev` in the
  // checkout — invisible in a fresh worktree, which is why it survived a build.
  const src = fs.readFileSync(
    path.join(REPO_ROOT, "scripts", "bundle-host.mjs"),
    "utf8"
  );

  it("excludes both non-production subtrees by name", () => {
    assert.match(src, /\["cache", "dev"\]\.map\(\(d\) => join\(REPO, "\.next", d\)\)/);
  });

  it("excludes each subtree itself, not only its contents", () => {
    // `startsWith(dir + sep)` alone copies the empty directory; the `src === d`
    // half is what keeps it out entirely.
    assert.match(src, /filter: \(src\) => !excluded\.some\(\(d\) => src === d \|\| src\.startsWith\(d \+ sep\)\)/);
  });

  it("still stages the manifests next start actually reads", () => {
    // The guard above must not grow into one that drops the build itself.
    assert.match(src, /prerender-manifest\.json/);
    assert.doesNotMatch(src, /join\(REPO, "\.next", "server"\)/);
  });
});
