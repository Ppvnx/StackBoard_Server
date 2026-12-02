// stageBuildDir: the production build lands beside `.next` and is swapped in,
// so the directory a running host serves from is never emptied under it.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { claimBuild, pruneTurbopackCache, stageBuildDir } from "../lib/build_dir.mjs";

const seed = () => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "sb-build-dir-"));
  for (const f of ["cache/turbopack/blob", "dev/lock", "server/old-route.js", "prerender-manifest.json", "types/validator.ts", "dev/types/validator.ts"]) {
    fs.mkdirSync(path.dirname(path.join(root, ".next", f)), { recursive: true });
    fs.writeFileSync(path.join(root, ".next", f), "old");
  }
  return root;
};
const has = (root, f) => fs.existsSync(path.join(root, f));
const read = (root, f) => fs.readFileSync(path.join(root, f), "utf8");

test("the live .next is untouched while the build runs; the cache goes with the build", () => {
  const root = seed();
  fs.mkdirSync(path.join(root, ".next-test", "dev", "types"), { recursive: true });
  fs.writeFileSync(path.join(root, ".next-test", "dev", "types", "validator.ts"), "old");
  const stage = stageBuildDir(root);
  assert.equal(stage.distDir, ".next-build");
  assert.ok(has(root, ".next/server/old-route.js"), "the host's routes are still on disk");
  assert.ok(has(root, ".next/dev/lock"), "the dev server's state stays put");
  assert.ok(has(root, ".next-build/cache/turbopack/blob"), "the build cache rides along");
  assert.ok(!has(root, ".next/cache"));
  assert.ok(!has(root, ".next/types"), "the last build's route types can't fail this one's type check");
  assert.ok(!has(root, ".next/dev/types"), "nor can a dev server's");
  assert.ok(!has(root, ".next-test/dev/types"), "nor an in-place test host's");
});

test("commit swaps the build in whole and keeps the cache and the dev state", () => {
  const root = seed();
  const stage = stageBuildDir(root);
  fs.mkdirSync(path.join(root, ".next-build", "server"), { recursive: true });
  fs.writeFileSync(path.join(root, ".next-build", "server", "new-route.js"), "new");
  fs.writeFileSync(path.join(root, ".next-build", "prerender-manifest.json"), "new");
  stage.commit();
  assert.equal(read(root, ".next/prerender-manifest.json"), "new");
  assert.ok(has(root, ".next/server/new-route.js"));
  assert.ok(!has(root, ".next/server/old-route.js"), "the old build is gone");
  assert.ok(has(root, ".next/cache/turbopack/blob"));
  assert.ok(has(root, ".next/dev/lock"));
  assert.ok(!has(root, ".next-build") && !has(root, ".next-old"), "no siblings left behind");
});

test("abort leaves the live build serving and brings the cache back", () => {
  const root = seed();
  stageBuildDir(root).abort();
  assert.equal(read(root, ".next/prerender-manifest.json"), "old");
  assert.ok(has(root, ".next/server/old-route.js"));
  assert.ok(has(root, ".next/cache/turbopack/blob"));
  assert.ok(!has(root, ".next-build"));
});

test("a build the CLI died under keeps its cache for the next one", () => {
  const root = seed();
  stageBuildDir(root); // killed here — the cache sits in .next-build
  stageBuildDir(root);
  assert.ok(has(root, ".next-build/cache/turbopack/blob"));
  assert.ok(!has(root, ".next/cache"));
});

test("a first build with no .next at all commits cleanly", () => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "sb-build-dir-"));
  const stage = stageBuildDir(root);
  fs.writeFileSync(path.join(root, ".next-build", "prerender-manifest.json"), "new");
  stage.commit();
  assert.ok(has(root, ".next/prerender-manifest.json"));
  assert.ok(!has(root, ".next-build"));
});

// ── claimBuild: two `next build`s on one tree destroy each other ───────────
// stageBuildDir is not reentrant — the second call moves the first's cache away
// and rm -rf's the dir it is still writing into. The lock is what makes the
// tests above describe the only sequence that can happen.

const ledgerDir = () => fs.mkdtempSync(path.join(os.tmpdir(), "sb-build-lock-"));

test("a second build on the same tree is refused while the first holds it", () => {
  const dir = ledgerDir();
  const lock = claimBuild("/repo", "stackboard restart", dir);
  assert.throws(() => claimBuild("/repo", "stackboard start", dir), /already running/);
  lock.release();
  claimBuild("/repo", "stackboard start", dir).release(); // the lock is given back
});

test("the lock is per tree — another checkout builds freely", () => {
  const dir = ledgerDir();
  claimBuild("/repo-a", "stackboard restart", dir);
  claimBuild("/repo-b", "stackboard restart", dir).release();
});

test("a build whose process died holds nothing — no stale lock to clear by hand", () => {
  const dir = ledgerDir();
  // What a SIGKILLed CLI leaves behind: a row naming a pid that is gone.
  fs.writeFileSync(
    path.join(dir, "build-2147483632.json"),
    JSON.stringify({ kind: "build", pid: 2147483632, root: "/repo", reason: "killed" })
  );
  claimBuild("/repo", "stackboard restart", dir).release();
});

// ── pruneTurbopackCache: the cache is an LSM store that never compacts ─────

const sizedCache = (bytes) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "sb-tp-cache-"));
  const seg = path.join(root, "turbopack", "v16.3.8-abc");
  fs.mkdirSync(seg, { recursive: true });
  fs.writeFileSync(path.join(seg, "00000002.sst"), Buffer.alloc(bytes));
  return root;
};

test("a cache under the ceiling is left alone", () => {
  const cache = sizedCache(1024);
  assert.equal(pruneTurbopackCache(cache, 4096), 0);
  assert.ok(fs.existsSync(path.join(cache, "turbopack", "v16.3.8-abc", "00000002.sst")));
});

test("a cache over the ceiling goes whole, and says what it freed", () => {
  const cache = sizedCache(8192);
  assert.equal(pruneTurbopackCache(cache, 4096), 8192);
  assert.ok(!fs.existsSync(path.join(cache, "turbopack")), "including the version dir a Next upgrade orphans");
  assert.ok(fs.existsSync(cache), "the cache dir itself stays — only Turbopack's subtree goes");
});

test("a limit of 0 disables the ceiling rather than pruning everything", () => {
  const cache = sizedCache(8192);
  assert.equal(pruneTurbopackCache(cache, 0), 0);
  assert.ok(fs.existsSync(path.join(cache, "turbopack")));
});

test("no cache yet is not an error", () => {
  assert.equal(pruneTurbopackCache(path.join(os.tmpdir(), "sb-nope-" + Date.now())), 0);
});

test("staging applies the ceiling before the build inherits the cache", () => {
  const root = seed();
  fs.writeFileSync(path.join(root, ".next", "cache", "turbopack", "big.sst"), Buffer.alloc(8192));
  stageBuildDir(root, 4096);
  assert.ok(!has(root, ".next-build/cache/turbopack"), "the build starts on a fresh cache, not a 26GB one");
  assert.ok(has(root, ".next/server/old-route.js"), "and the live host is still untouched");
});
