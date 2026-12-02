/**
 * Guards D18's no-WebView audit: `scripts/check-no-webview.sh` really fails when
 * an embedded-browser package appears in the Flutter client.
 *
 * The ban is the reason D18 exists at all — a Mermaid fence is rendered by the
 * host and drawn natively, and a custom tab and a Claude Artifact gallery go to
 * the system browser, all three because embedding a page is not allowed. A ban
 * lasts exactly as long as the check that enforces it, and the way a grep dies
 * is silently: a renamed manifest, a tightened pattern, a `|| true` in the wrong
 * place, and it passes forever while an iframe grows back.
 *
 * So both directions are asserted — declared, resolved AND imported — rather
 * than trusted. Nothing mutates the working tree: each case runs against a COPY
 * holding only what the check reads, which doubles as proof it needs no Flutter,
 * no `node_modules` and no board.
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
  "flutter_client/lib",
  "flutter_client/pubspec.yaml",
  "flutter_client/pubspec.lock",
  "scripts/check-no-webview.sh",
];

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-webview-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-no-webview.sh")], { encoding: "utf8" });

const client = (dir, ...rel) => path.join(dir, "flutter_client", ...rel);

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the no-WebView audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected a clean tree to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /no WebView/);
  });

  // The three ways one arrives: someone adds it, someone pulls in a package that
  // depends on it, someone vendors it and imports it.
  for (const name of ["webview_flutter", "flutter_inappwebview", "webview_windows"]) {
    it(`fails when ${name} is declared in pubspec.yaml`, () => {
      const dir = sandbox();
      const file = client(dir, "pubspec.yaml");
      fs.writeFileSync(
        file,
        fs.readFileSync(file, "utf8").replace("  cupertino_icons:", `  ${name}: ^4.0.0\n  cupertino_icons:`)
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, `${name} in pubspec.yaml must fail the check`);
      assert.match(run.stderr, /an embedded-browser package is in .*pubspec\.yaml/);
      assert.match(run.stderr, new RegExp(name));
    });

    it(`fails when ${name} is only resolved into pubspec.lock`, () => {
      // A transitive one counts: the package ships in the app either way, and
      // this is how it would actually arrive — nobody types it into the manifest
      // the policy tells them not to touch.
      const dir = sandbox();
      const file = client(dir, "pubspec.lock");
      fs.writeFileSync(
        file,
        fs.readFileSync(file, "utf8").replace(
          "packages:\n",
          `packages:\n  ${name}:\n    dependency: transitive\n    description:\n      name: ${name}\n    source: hosted\n    version: "4.0.0"\n`
        )
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, `${name} in pubspec.lock must fail the check`);
      assert.match(run.stderr, /an embedded-browser package is in .*pubspec\.lock/);
    });
  }

  // Both quote styles: `prefer_single_quotes` is commented out in
  // `analysis_options.yaml`, so a double-quoted import is valid Dart in this
  // client and an import leg that only matched `'` would wave it through.
  for (const quote of ["'", '"']) {
    it(`fails when a Dart source imports one with ${quote === "'" ? "single" : "double"} quotes`, () => {
      const dir = sandbox();
      const file = client(dir, "lib", "screens", "custom_tab.dart");
      fs.writeFileSync(
        file,
        `import ${quote}package:webview_flutter/webview_flutter.dart${quote};\n${fs.readFileSync(file, "utf8")}`
      );

      const run = check(dir);
      assert.notEqual(run.status, 0, "importing an embedded browser must fail the check");
      assert.match(run.stderr, /is imported/);
      assert.match(run.stderr, /custom_tab\.dart/);
    });
  }

  it("still allows prose about the ban, and packages that merely start with 'web'", () => {
    // The dependency policy has to be able to explain why the package is absent,
    // and `flutter_web_plugins` / `url_launcher_web` are in the lock already. A
    // check that fired on either would be turned off within a week.
    const dir = sandbox();
    const file = client(dir, "pubspec.yaml");
    fs.writeFileSync(
      file,
      fs
        .readFileSync(file, "utf8")
        .replace("dependencies:", "# No webview_flutter here: D18 forbids one.\ndependencies:\n  web_socket_channel_extra: ^1.0.0")
    );

    const run = check(dir);
    assert.equal(run.status, 0, `a comment about the ban must not fail it:\n${run.stderr}`);
  });
});
