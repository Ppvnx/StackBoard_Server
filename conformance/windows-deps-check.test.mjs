/**
 * Guards D1's Windows audit: `scripts/check-windows-deps.sh` really fails when a
 * dependency, an exemption or the Windows target itself goes wrong.
 *
 * Nothing on this project builds Windows — there is no Windows machine, by
 * decision — so this audit is the ONLY thing standing between D1's claim and a
 * dependency that was never going to link there. That makes its failure modes
 * the interesting half: a check that can only pass is not a check, and one that
 * quietly stops reading (a renamed key, a pubspec whose indentation moved, an
 * allowlist that swallows everything) would keep printing ✓ forever.
 *
 * Two of the cases below are the reason the allowlist has rules at all. An entry
 * that outlives the package's own limitation, and an exempt package imported
 * where Windows can reach it, are how an exemption turns into an unaudited hole
 * — the second silently, since a plugin import compiles on every platform and
 * only throws in front of the user.
 *
 * Nothing mutates the working tree: every case runs against a COPY holding only
 * what the check reads, which doubles as proof it needs no Flutter, no
 * `node_modules` and no board. It does read the real pub cache — that is where
 * the platform declarations live, and `flutter pub get` has populated it for any
 * tree where the Flutter gate can run at all.
 */
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/** Everything the check script touches, and nothing else. */
const COPIED = [
  "flutter_client/pubspec.yaml",
  "flutter_client/pubspec.lock",
  "flutter_client/lib",
  "flutter_client/windows",
  "flutter_client/tool/check_windows_deps.mjs",
  "packaging/windows-deps-allow.txt",
  "scripts/check-windows-deps.sh",
];

const ALLOWLIST = "packaging/windows-deps-allow.txt";
const PUBSPEC = "flutter_client/pubspec.yaml";
const CMAKE = "flutter_client/windows/CMakeLists.txt";
const RUNNER_RC = "flutter_client/windows/runner/Runner.rc";
const GENERATED = "flutter_client/windows/flutter/generated_plugins.cmake";

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-windeps-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-windows-deps.sh")], { encoding: "utf8" });

/** Rewrite one copied file through `edit`, asserting the edit changed something. */
function mutate(dir, rel, edit) {
  const file = path.join(dir, rel);
  const before = fs.readFileSync(file, "utf8");
  const after = edit(before);
  assert.notEqual(after, before, `the mutation did not change ${rel} — the test asserts nothing`);
  fs.writeFileSync(file, after);
}

/** A `lib/` file importing the exempt package, with whatever guard is given. */
function addImporter(dir, body) {
  fs.writeFileSync(
    path.join(dir, "flutter_client/lib/push/_probe.dart"),
    `import 'dart:io';\nimport 'package:firebase_messaging/firebase_messaging.dart';\n\n${body}\n`
  );
}

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the Windows dependency audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected the committed tree to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /direct dependencies support Windows/);
    assert.match(run.stdout, /firebase_messaging exempt/);
    assert.match(run.stdout, /complete StackBoard target/);

    // The verdict alone would read identically if the reader had stopped
    // parsing and resolved nothing, so the evidence is the per-dependency
    // listing: a package that supports Windows, and the exempt one printed with
    // the platforms it actually declares plus why it is passing anyway.
    assert.match(run.stdout, /^ +path_provider +(?=.*\bwindows\b)(?!.*exempt).*$/m);
    // Its platform list is pinned exactly, the way the un-exempted case below
    // pins it: were `windows` to appear there the audit fails anyway, since an
    // exemption that outlived the limitation is itself a failure.
    assert.match(
      run.stdout,
      /^ +firebase_messaging +android, ios, macos, web +— exempt by packaging\/windows-deps-allow\.txt$/m
    );
  });

  // ── the dependency set ──────────────────────────────────────────────────

  it("fails when a dependency without Windows support is not exempt", () => {
    // The whole point: `firebase_messaging` publishes android/ios/macos/web,
    // and without its written exemption the audit must say so rather than
    // resolve the package and shrug.
    const dir = sandbox();
    mutate(dir, ALLOWLIST, (text) => text.replace(/^firebase_messaging\s.*$/m, ""));

    const run = check(dir);
    assert.notEqual(run.status, 0, "an unexplained Windows gap must fail D1's audit");
    assert.match(run.stderr, /firebase_messaging declares no Windows support \(android, ios, macos, web\)/);
  });

  it("fails when the exemption is only COMMENTED into the allowlist", () => {
    // The failure a plain `grep firebase_messaging` would sail past: the prose
    // explaining an exemption outliving the exemption itself.
    const dir = sandbox();
    mutate(dir, ALLOWLIST, (text) => text.replace(/^firebase_messaging\s/m, "# firebase_messaging "));

    const run = check(dir);
    assert.notEqual(run.status, 0, "a commented-out entry exempts nothing");
    assert.match(run.stderr, /firebase_messaging declares no Windows support/);
  });

  it("fails when the allowlist file is missing entirely", () => {
    const dir = sandbox();
    fs.rmSync(path.join(dir, ALLOWLIST));

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /windows-deps-allow\.txt is missing/);
  });

  it("fails when a dependency is added without resolving it", () => {
    // `pubspec.yaml` is a closed set; an edit under a parallel branch that never
    // ran `flutter pub get` has no declaration to read, and guessing would be
    // the one outcome worse than failing.
    const dir = sandbox();
    mutate(dir, PUBSPEC, (text) => text.replace(/^dependencies:$/m, "dependencies:\n  some_package: ^1.0.0"));

    const run = check(dir);
    assert.notEqual(run.status, 0, "an unresolved dependency cannot be audited");
    assert.match(run.stderr, /no resolved version for some_package — run `flutter pub get`/);
  });

  // ── the allowlist cannot rot into a hole ────────────────────────────────

  it("fails when an exemption carries no reason", () => {
    const dir = sandbox();
    mutate(dir, ALLOWLIST, (text) => text.replace(/^firebase_messaging\s.*$/m, "firebase_messaging"));

    const run = check(dir);
    assert.notEqual(run.status, 0, "an exemption is a written decision, not a suppression");
    assert.match(run.stderr, /exempts firebase_messaging with no reason/);
  });

  it("fails when the allowlist exempts a package that DOES support Windows", () => {
    // The entry that outlives the limitation. Left alone it silently un-audits a
    // package, and it is exactly what a copy-pasted line produces.
    const dir = sandbox();
    mutate(dir, ALLOWLIST, (text) => `${text}\nurl_launcher  stale entry\n`);

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /exempts url_launcher, which DOES declare Windows support/);
  });

  it("fails when the allowlist exempts something that is not a dependency", () => {
    const dir = sandbox();
    mutate(dir, ALLOWLIST, (text) => `${text}\nsome_package  left behind by a removed dependency\n`);

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /exempts some_package, which is not a direct dependency/);
  });

  // ── an exempt package may only be reached where it exists ───────────────

  it("fails when an exempt package is imported outside a platform guard", () => {
    const dir = sandbox();
    addImporter(dir, "Future<void> register() => FirebaseMessaging.instance.getToken();");

    const run = check(dir);
    assert.notEqual(run.status, 0, "an unguarded import is how the exemption becomes a hole");
    assert.match(run.stderr, /_probe\.dart imports package:firebase_messaging\/… outside a platform guard/);
  });

  it("fails when the only guard is in a comment", () => {
    // The prose explaining a guard outliving the guard — the same failure the
    // URL-scheme audit strips comments to catch.
    const dir = sandbox();
    addImporter(
      dir,
      "// Phones only: Platform.isIOS || Platform.isAndroid.\n" +
        "Future<void> register() => FirebaseMessaging.instance.getToken();"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a commented guard guards nothing");
    assert.match(run.stderr, /_probe\.dart imports package:firebase_messaging\/… outside a platform guard/);
  });

  it("passes when that same import IS guarded", () => {
    // The rule is "only where it is supported", not "never" — M3-F10 imports it
    // for real, behind exactly this guard.
    const dir = sandbox();
    addImporter(
      dir,
      "Future<void> register() async {\n" +
        "  if (!Platform.isIOS && !Platform.isAndroid) return;\n" +
        "  await FirebaseMessaging.instance.getToken();\n" +
        "}"
    );

    const run = check(dir);
    assert.equal(run.status, 0, `a guarded import is the supported shape:\n${run.stdout}${run.stderr}`);
  });

  // ── the Windows target itself ───────────────────────────────────────────

  it("fails when a Windows runner file is missing", () => {
    const dir = sandbox();
    fs.rmSync(path.join(dir, "flutter_client/windows/runner/main.cpp"));

    const run = check(dir);
    assert.notEqual(run.status, 0, "a target missing its entry point could never build");
    assert.match(run.stderr, /windows\/runner\/main\.cpp is missing/);
  });

  it("fails when the executable reverts to the pre-rename product name", () => {
    const dir = sandbox();
    mutate(dir, CMAKE, (text) => text.replace('set(BINARY_NAME "StackBoard")', 'set(BINARY_NAME "flutter_client")'));

    const run = check(dir);
    assert.notEqual(run.status, 0, "M3-F0's identity is one name on all four platforms");
    assert.match(run.stderr, /does not set BINARY_NAME to "StackBoard"/);
  });

  it("fails when the file properties name the old identity", () => {
    const dir = sandbox();
    mutate(dir, RUNNER_RC, (text) => text.replace('VALUE "ProductName", "StackBoard"', 'VALUE "ProductName", "flutter_client"'));

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /Runner\.rc's ProductName is not "StackBoard"/);
  });

  it("fails when the generated plugin registration is stale", () => {
    // The only evidence in the tree that the Windows target was regenerated
    // against the current dependency set. A plugin added without `flutter pub
    // get` is invisible on a machine that never builds Windows.
    const dir = sandbox();
    mutate(dir, GENERATED, (text) => text.replace(/^\s*tray_manager\s*$/m, ""));

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /does not list tray_manager, which implements Windows/);
  });
});
