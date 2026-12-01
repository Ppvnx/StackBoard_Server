/**
 * Guards D2's app-lifetime audit: `scripts/check-app-lifetime.sh` really fails
 * when the macOS app goes back to terminating with its last window.
 *
 * This is the regression M3-F3 shipped with and a verifier caught by clicking a
 * real close button: `tray.dart` hid the window correctly, AppKit then asked
 * `applicationShouldTerminateAfterLastWindowClosed`, the Flutter template's
 * `true` answered, and the process — menu-bar item included — went away. No
 * Dart test could see it, because there is no Dart frame left after the hide,
 * and `flutter build` links the wrong answer as happily as the right one.
 *
 * A grep-shaped guard for something that expensive has to be a guard, and the
 * way a grep dies is silently — a renamed file, a reformat, a `|| true`. So
 * both directions are asserted here, and the reformat cases are asserted too:
 * `flutter create` writes the template's answer back, and `swift-format` will
 * move the braces. Nothing mutates the working tree — each case runs against a
 * COPY holding only what the check reads, which doubles as proof it needs no
 * Flutter, no `node_modules` and no board.
 */
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DELEGATE = "flutter_client/macos/Runner/AppDelegate.swift";
const COPIED = [DELEGATE, "scripts/check-app-lifetime.sh"];

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-lifetime-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-app-lifetime.sh")], { encoding: "utf8" });

/** Replace the delegate wholesale — the cases below differ in shape, not a token. */
function writeDelegate(dir, source) {
  fs.writeFileSync(path.join(dir, DELEGATE), source);
}

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the macOS app-lifetime audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected the committed delegate to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /outlives its last window/);
  });

  it("fails on the Flutter template's answer — the exact shipped regression", () => {
    const dir = sandbox();
    const file = path.join(dir, DELEGATE);
    // One token, which is all the regression ever was.
    writeDelegate(dir, fs.readFileSync(file, "utf8").replace("return false", "return true"));

    const run = check(dir);
    assert.notEqual(run.status, 0, "returning true must fail the check");
    assert.match(run.stderr, /returns 'true'/);
    assert.match(run.stderr, /quits the app/);
  });

  it("fails when the override is dropped entirely", () => {
    // AppKit's own default is to terminate, so an absent override is the same
    // bug arrived by deletion rather than by edit.
    const dir = sandbox();
    writeDelegate(
      dir,
      [
        "import Cocoa",
        "import FlutterMacOS",
        "",
        "@main",
        "class AppDelegate: FlutterAppDelegate {",
        "  override func applicationSupportsSecureRestorableState(_ app: NSApplication) -> Bool {",
        "    return true",
        "  }",
        "}",
        "",
      ].join("\n")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a missing override must fail the check");
    assert.match(run.stderr, /does not override/);
  });

  it("is not satisfied by a comment saying the right thing", () => {
    const dir = sandbox();
    writeDelegate(
      dir,
      [
        "import Cocoa",
        "import FlutterMacOS",
        "",
        "@main",
        "class AppDelegate: FlutterAppDelegate {",
        "  // applicationShouldTerminateAfterLastWindowClosed should return false",
        "  /* return false — the app outlives its last window */",
        "  override func applicationSupportsSecureRestorableState(_ app: NSApplication) -> Bool {",
        "    return true",
        "  }",
        "}",
        "",
      ].join("\n")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "prose about the rule must not stand in for it");
    assert.match(run.stderr, /does not override/);
  });

  it("survives a reformat that moves the body onto the signature's line", () => {
    // swift-format and a hand edit both do this, and a line-oriented grep would
    // start failing on correct code — which is how a check gets deleted.
    const dir = sandbox();
    writeDelegate(
      dir,
      [
        "import Cocoa",
        "import FlutterMacOS",
        "",
        "@main",
        "class AppDelegate: FlutterAppDelegate {",
        "  override func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication)",
        "    -> Bool",
        "  { return false }",
        "}",
        "",
      ].join("\n")
    );

    const run = check(dir);
    assert.equal(run.status, 0, `a reformatted-but-correct delegate must pass:\n${run.stderr}`);
  });

  it("fails when the file is gone", () => {
    const dir = sandbox();
    fs.rmSync(path.join(dir, DELEGATE));

    const run = check(dir);
    assert.notEqual(run.status, 0, "a missing delegate must fail the check");
    assert.match(run.stderr, /is missing/);
  });
});
