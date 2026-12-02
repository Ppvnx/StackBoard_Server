/**
 * Guards the HTML-renderer fence: `scripts/check-email-html.sh` really fails
 * when `flutter_widget_from_html_core` is imported anywhere but the email
 * widget, and when that widget is mounted anywhere but the Email screen.
 *
 * The failure this catches is the check rotting into a no-op — a renamed file
 * or a tightened pattern that passes forever while a second HTML surface grows
 * in the tree. Prose mentions must NOT trip it: the widget's own header and
 * the pubspec describe the package by name.
 *
 * Each case runs against a COPY holding only what the check reads, so nothing
 * mutates the working tree and the check is proved to need no Flutter.
 */
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const COPIED = ["flutter_client/lib", "scripts/check-email-html.sh"];
const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-email-html-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

function run(dir) {
  const r = spawnSync("bash", [path.join(dir, "scripts/check-email-html.sh")], { encoding: "utf8" });
  return { status: r.status, out: `${r.stdout}${r.stderr}` };
}

after(() => {
  for (const d of temps) fs.rmSync(d, { recursive: true, force: true });
});

describe("scripts/check-email-html.sh", () => {
  it("passes on the tree as committed", () => {
    const r = run(sandbox());
    assert.equal(r.status, 0, r.out);
  });

  it("fails when a second file imports the package — even one that only mentions it in a comment elsewhere", () => {
    const dir = sandbox();
    fs.writeFileSync(
      path.join(dir, "flutter_client/lib/screens/rogue.dart"),
      "// flutter_widget_from_html_core is only named here in prose\n" +
        "import 'package:flutter_widget_from_html_core/flutter_widget_from_html_core.dart';\n"
    );
    const r = run(dir);
    assert.equal(r.status, 1);
    assert.match(r.out, /rogue\.dart imports flutter_widget_from_html/);
  });

  it("ignores a file that only names the package in a comment", () => {
    const dir = sandbox();
    fs.writeFileSync(
      path.join(dir, "flutter_client/lib/screens/prose.dart"),
      "// import 'package:flutter_widget_from_html_core/x.dart'; — described, not done\n"
    );
    assert.equal(run(dir).status, 0);
  });

  it("fails when a screen other than Email mounts the widget", () => {
    const dir = sandbox();
    fs.writeFileSync(
      path.join(dir, "flutter_client/lib/screens/other.dart"),
      "import '../ui/email_html.dart';\n"
    );
    const r = run(dir);
    assert.equal(r.status, 1);
    assert.match(r.out, /other\.dart imports ui\/email_html\.dart/);
  });

  it("fails when the fenced widget stops importing the package (an empty fence)", () => {
    const dir = sandbox();
    const widget = path.join(dir, "flutter_client/lib/ui/email_html.dart");
    fs.writeFileSync(widget, fs.readFileSync(widget, "utf8").replace(/^import 'package:flutter_widget_from_html_core.*\n/m, ""));
    const r = run(dir);
    assert.equal(r.status, 1);
    assert.match(r.out, /no longer imports/);
  });
});
