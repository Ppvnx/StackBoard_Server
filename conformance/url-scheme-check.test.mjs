/**
 * Guards D11's `stackboard://` audit: `scripts/check-url-scheme.sh` really fails
 * when one of the four platform registrations goes missing.
 *
 * The scheme is what makes connecting Slack possible at all on this client — the
 * broker hands the tokens back in a URL fragment, and only the process the URL is
 * delivered to can read one. A registration lives in a per-platform manifest that
 * nobody opens twice: delete the four lines from `macos/Runner/Info.plist` and
 * every widget test still passes, every build still links, and the flow silently
 * stops working on that platform alone. Two of the four targets are not even
 * BUILT this phase, so nothing but this check stands between them and rot.
 *
 * A grep dies silently — a renamed file, a loosened pattern, a `|| true` in the
 * wrong place — so both directions are asserted rather than trusted, and each
 * removal is the realistic one: the whole block, the marker that makes it
 * functional, the filter it has to live inside. Nothing mutates the working tree:
 * every case runs against a COPY holding only what the check reads, which doubles
 * as proof it needs no Flutter, no `node_modules` and no board.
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
  "flutter_client/macos/Runner/Info.plist",
  "flutter_client/ios/Runner/Info.plist",
  "flutter_client/android/app/src/main/AndroidManifest.xml",
  "flutter_client/windows/stackboard-url-scheme.reg",
  "scripts/check-url-scheme.sh",
];

const MACOS_PLIST = "flutter_client/macos/Runner/Info.plist";
const IOS_PLIST = "flutter_client/ios/Runner/Info.plist";
const ANDROID_MANIFEST = "flutter_client/android/app/src/main/AndroidManifest.xml";
const WINDOWS_REG = "flutter_client/windows/stackboard-url-scheme.reg";

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-urlscheme-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-url-scheme.sh")], { encoding: "utf8" });

/** Rewrite one copied file through `edit`, asserting the edit changed something. */
function mutate(dir, rel, edit) {
  const file = path.join(dir, rel);
  const before = fs.readFileSync(file, "utf8");
  const after = edit(before);
  assert.notEqual(after, before, `the mutation did not change ${rel} — the test asserts nothing`);
  fs.writeFileSync(file, after);
}

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the stackboard:// URL-scheme audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected the committed tree to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /registered in all four platform manifests/);
  });

  // ── the two Apple targets ───────────────────────────────────────────────

  for (const [name, rel] of [
    ["macOS", MACOS_PLIST],
    ["iOS", IOS_PLIST],
  ]) {
    it(`fails when ${name}'s CFBundleURLTypes block is deleted`, () => {
      const dir = sandbox();
      mutate(dir, rel, (text) =>
        text.replace(/\t<key>CFBundleURLTypes<\/key>\n\t<array>[\s\S]*?\n\t<\/array>\n/, "")
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, `${name} losing its registration must fail the check`);
      assert.match(run.stderr, /does not register stackboard:\/\//);
    });

    it(`fails when ${name} registers a DIFFERENT scheme`, () => {
      const dir = sandbox();
      mutate(dir, rel, (text) =>
        text.replace("<string>stackboard</string>", "<string>stackboardx</string>")
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, "a near-miss scheme registers nothing");
      assert.match(run.stderr, /does not register stackboard:\/\//);
    });

    it(`fails when ${name} only MENTIONS the scheme in a comment`, () => {
      // The failure mode a plain `grep stackboard` would sail past: the prose
      // explaining the registration outliving the registration itself.
      const dir = sandbox();
      mutate(dir, rel, (text) =>
        text.replace(
          "<string>stackboard</string>",
          "<!-- the app answers <string>stackboard</string> -->"
        )
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, "a commented-out registration registers nothing");
      assert.match(run.stderr, /does not register stackboard:\/\//);
    });

    it(`fails when ${name}'s Info.plist is missing entirely`, () => {
      const dir = sandbox();
      fs.rmSync(path.join(dir, rel));

      const run = check(dir);
      assert.notEqual(run.status, 0);
      assert.match(run.stderr, /Info\.plist is missing/);
    });
  }

  // ── Android ─────────────────────────────────────────────────────────────

  it("fails when Android's VIEW intent-filter is deleted", () => {
    const dir = sandbox();
    mutate(dir, ANDROID_MANIFEST, (text) =>
      text.replace(/ *<intent-filter>\n(?:(?! *<\/intent-filter>).)*VIEW[\s\S]*?<\/intent-filter>\n/, "")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "Android losing its filter must fail the check");
    assert.match(run.stderr, /no VIEW intent-filter for stackboard:\/\//);
  });

  it("fails when Android declares the scheme OUTSIDE a VIEW filter", () => {
    // `<data android:scheme>` in the launcher filter registers nothing at all,
    // and it is exactly what a careless merge produces.
    const dir = sandbox();
    mutate(dir, ANDROID_MANIFEST, (text) =>
      text.replace(
        /<action android:name="android\.intent\.action\.VIEW"\/>\n/,
        '<action android:name="android.intent.action.SEND"/>\n'
      )
    );

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /no VIEW intent-filter for stackboard:\/\//);
  });

  it("fails when the Android manifest is missing entirely", () => {
    const dir = sandbox();
    fs.rmSync(path.join(dir, ANDROID_MANIFEST));

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /AndroidManifest\.xml is missing/);
  });

  // ── Windows ─────────────────────────────────────────────────────────────

  it("fails when the Windows registration file is missing", () => {
    const dir = sandbox();
    fs.rmSync(path.join(dir, WINDOWS_REG));

    const run = check(dir);
    assert.notEqual(run.status, 0, "Windows has no manifest — the .reg IS the registration");
    assert.match(run.stderr, /stackboard-url-scheme\.reg is missing/);
  });

  it('fails when the Windows registration drops the "URL Protocol" marker', () => {
    // Without it the shell will not route the scheme, however complete the rest
    // of the key looks.
    const dir = sandbox();
    mutate(dir, WINDOWS_REG, (text) => text.replace(/^"URL Protocol"=""$/m, ""));

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /missing the "URL Protocol" marker/);
  });

  it("fails when the Windows open command drops the URL", () => {
    const dir = sandbox();
    mutate(dir, WINDOWS_REG, (text) => text.replace(' \\"%1\\"', ""));

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /open command drops the URL/);
  });

  it("fails when the Windows class key is renamed", () => {
    const dir = sandbox();
    mutate(dir, WINDOWS_REG, (text) =>
      text.replace(/\\Classes\\stackboard\]/, "\\Classes\\stackboardx]")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /does not declare the stackboard class key/);
  });

  it("fails when the Windows registration is only its own prose", () => {
    // Every functional line commented out, the explanation left behind — the
    // `.reg` equivalent of the plist comment case above.
    const dir = sandbox();
    mutate(dir, WINDOWS_REG, (text) =>
      text
        .split("\n")
        .map((line) => (line.trim() === "" || line.trim().startsWith(";") ? line : `; ${line}`))
        .join("\n")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "commented-out registry lines register nothing");
    assert.match(run.stderr, /does not declare the stackboard class key/);
  });
});
