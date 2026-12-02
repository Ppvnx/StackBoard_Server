/**
 * D20 / D21 — the completeness ratchet for workstream C.
 *
 * The other files under `test/platform/` each assert one card's decision. This
 * one asserts that the SET is complete: it enumerates the resolvers that
 * actually exist in `lib/platform/` and fails when any of them is untested,
 * untyped, or asserted on only one branch.
 *
 * Why a derived enumeration rather than a hand-written checklist: this
 * workstream is built blind, so "we tested both branches" is the entire basis
 * for any claim it makes. A checklist rots the moment a later card adds a
 * resolver and forgets to update it — and it would rot SILENTLY, leaving a
 * confident claim covering code nobody exercised. Globbing the directory means
 * a new resolver arrives already failing until someone tests it.
 *
 * There is one hand-written list here, and it is deliberate: MANDATED_DECISIONS
 * pins the five decisions M0-F18…F22 were commissioned to make. The glob catches
 * resolvers ADDED without tests; the manifest catches a resolver DELETED, which
 * a glob by construction cannot see.
 *
 * Pure static analysis — no host, no network, no spawns.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const PLATFORM_DIR = path.join(REPO_ROOT, "lib", "platform");
const TEST_DIR = path.join(REPO_ROOT, "test", "platform");

const stripComments = (src) =>
  src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

const read = (file) => fs.readFileSync(file, "utf8");

/** Every platform-decision module, discovered rather than listed. */
const MODULES = fs
  .readdirSync(PLATFORM_DIR)
  .filter((f) => f.endsWith(".mjs"))
  .sort()
  .map((file) => {
    const base = file.replace(/\.mjs$/, "");
    const source = stripComments(read(path.join(PLATFORM_DIR, file)));
    // `export function name(firstParam` — the first parameter tells us whether
    // this is a platform DECISION (branch chosen by an argument) or a shared
    // mechanism that merely lives beside them.
    const exports = [...source.matchAll(/export\s+function\s+(\w+)\s*\(\s*(\w+)?/g)].map((m) => ({
      name: m[1],
      takesPlatform: m[2] === "platform",
    }));
    return { file, base, source, exports };
  });

/** All test sources concatenated — a resolver may legitimately be asserted from
 *  any file under test/platform (the call-site checks cross module lines). */
const TEST_FILES = fs
  .readdirSync(TEST_DIR)
  .filter((f) => f.endsWith(".test.mjs"))
  .sort();
const ALL_TEST_SRC = TEST_FILES.map((f) => read(path.join(TEST_DIR, f))).join("\n");

/**
 * The decisions M0-F18…F22 were commissioned to make, as named by M0-F23's
 * acceptance. Each maps to the resolver that must still exist and be covered.
 */
const MANDATED_DECISIONS = {
  "restart trigger (M0-F18)": ["restart.mjs", "restartTrigger"],
  "daemon transport (M0-F19)": ["daemon_socket.mjs", "daemonSocket"],
  "hook command set (M0-F20)": ["hooks.mjs", "resolveHooksConfig"],
  "memory link kind (M0-F21)": ["memory_link.mjs", "dirLinkKind"],
  "shelled binary — port listeners (M0-F22)": ["binaries.mjs", "portListenerProbe"],
  "shelled binary — worktree sweep (M0-F22)": ["binaries.mjs", "localWorktreeSweep"],
  "shelled binary — python3 (M0-F22)": ["binaries.mjs", "python3Candidates"],
  "shelled binary — login shell (M0-F22)": ["binaries.mjs", "loginShell"],
  "mkcert CAROOT (M0-F23)": ["mkcert.mjs", "mkcertRootCa"],
};

/** The four committed hook files, all of which must be asserted both ways. */
const HOOK_FILES = ["settings.json", "manager-settings.json", "chat-settings.json", "aux-settings.json"];

describe("every platform decision module has a test file", () => {
  for (const { file, base } of MODULES) {
    it(`${file} is covered by test/platform/${base}.test.mjs`, () => {
      assert.ok(
        TEST_FILES.includes(`${base}.test.mjs`),
        `lib/platform/${file} has no test/platform/${base}.test.mjs — a platform ` +
          `branch nobody asserts is a branch nobody has ever run`
      );
    });
  }
});

describe("every exported resolver is typed in its .d.mts sidecar", () => {
  for (const { file, base, exports } of MODULES) {
    it(`${base}.d.mts declares all ${exports.length} export(s)`, () => {
      const dts = path.join(PLATFORM_DIR, `${base}.d.mts`);
      assert.ok(fs.existsSync(dts), `lib/platform/${base}.d.mts is missing`);
      const declared = read(dts);
      for (const { name } of exports)
        assert.match(
          declared,
          new RegExp(`export\\s+function\\s+${name}\\b`),
          `${name} is exported by ${file} but not declared in ${base}.d.mts`
        );
    });
  }
});

describe("every platform-taking resolver is asserted on BOTH branches", () => {
  for (const { file, exports } of MODULES) {
    for (const { name, takesPlatform } of exports.filter((e) => e.takesPlatform)) {
      void takesPlatform;
      it(`${file}: ${name}() is exercised with "darwin" and with "win32"`, () => {
        for (const platform of ["darwin", "win32"]) {
          assert.match(
            ALL_TEST_SRC,
            new RegExp(`\\b${name}\\s*\\(\\s*"${platform}"`),
            `no test calls ${name}("${platform}", …) — this workstream is built ` +
              `blind, so an unasserted branch is an unsupported claim`
          );
        }
      });
    }
  }
});

describe("the decisions M0-F18…F22 were commissioned to make still exist", () => {
  for (const [decision, [file, resolver]] of Object.entries(MANDATED_DECISIONS)) {
    it(`${decision} → ${file}:${resolver}()`, () => {
      const mod = MODULES.find((m) => m.file === file);
      assert.ok(mod, `lib/platform/${file} is gone — ${decision} has no resolver`);
      assert.ok(
        mod.exports.some((e) => e.name === resolver),
        `${file} no longer exports ${resolver}() — ${decision} lost its resolver`
      );
    });
  }
});

describe("the hook command set is asserted for all four committed files", () => {
  for (const hookFile of HOOK_FILES) {
    it(`${hookFile} appears in the hook branch assertions`, () => {
      const src = read(path.join(TEST_DIR, "hooks.test.mjs"));
      assert.ok(
        src.includes(hookFile),
        `hooks/${hookFile} is never named in hooks.test.mjs — its Windows ` +
          `rewrite and its macOS identity are both unproven`
      );
      assert.ok(
        fs.existsSync(path.join(REPO_ROOT, "hooks", hookFile)),
        `hooks/${hookFile} is asserted but no longer exists`
      );
    });
  }
});

describe("the pattern itself holds: a branch is an argument, never process.platform", () => {
  for (const { file, source } of MODULES) {
    it(`lib/platform/${file} never reads process.platform`, () => {
      assert.doesNotMatch(
        source,
        /process\.platform/,
        `lib/platform/${file} reads process.platform — that branch cannot be ` +
          `reached from macOS, so it can never be tested here`
      );
    });
  }
});
