/**
 * Guards `scripts/check-list-keepalive.sh`: every lazy list in the Flutter
 * client really is held to `addAutomaticKeepAlives: false`, the workaround for
 * the `!debugNeedsLayout` SelectionArea crash pinned by
 * `flutter_client/test/selection_keepalive_test.dart`.
 *
 * Both directions are asserted: a check that only ever passes is a check that
 * has rotted — a loosened pattern or a `|| true` in the wrong place would let
 * the next `ListView(` bring the crash back silently.
 *
 * Nothing mutates the working tree: each case runs against a COPY holding only
 * what the check reads.
 */
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const COPIED = ["flutter_client/lib", "scripts/check-list-keepalive.sh"];
const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-keepalive-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-list-keepalive.sh")], { encoding: "utf8" });

const screen = (dir, name) => path.join(dir, "flutter_client", "lib", "screens", name);

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the lazy-list keep-alive audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected a clean tree to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /every lazy list opts out/);
  });

  it("fails when a screen adds a ListView with the default", () => {
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "board.dart"),
      "\nWidget plainList() => ListView(children: const [Text('x')]);\n"
    );
    const run = check(dir);
    assert.notEqual(run.status, 0, "a lazy list with the default must fail the check");
    assert.match(run.stderr, /board\.dart:\d+/);
  });

  it("fails when the flag is dropped from an existing list", () => {
    // The flag must be inside THAT list's own parens: removing one occurrence
    // must be caught even though its neighbours still carry theirs.
    const dir = sandbox();
    const file = screen(dir, "notifications.dart");
    const source = fs.readFileSync(file, "utf8");
    assert.match(source, /addAutomaticKeepAlives: false,/);
    fs.writeFileSync(file, source.replace("addAutomaticKeepAlives: false,", ""));
    const run = check(dir);
    assert.notEqual(run.status, 0, "a list that lost its flag must fail the check");
    assert.match(run.stderr, /notifications\.dart:\d+/);
  });
});
