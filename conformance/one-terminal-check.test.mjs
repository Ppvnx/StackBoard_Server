/**
 * Guards D6's one-terminal audit: `scripts/check-one-terminal.sh` really fails
 * when a live surface loses its terminal, and when something outside
 * `lib/terminal/` opens a socket of its own.
 *
 * The failure this catches is the check rotting into a no-op. Both halves of
 * D6's claim — "ONE widget, eight surfaces" and "nothing else opens a socket" —
 * are only as good as the grep that enforces them, and a grep that has silently
 * stopped matching (a renamed file, a tightened pattern, a `|| true` in the
 * wrong place) passes forever while the second socket that breaks gap-free
 * reconnect sits in the tree.
 *
 * The prose direction matters as much as the code one: several files DESCRIBE
 * the terminal WebSocket in comments and one builds its url without connecting.
 * A check that flagged those would be turned off within a week, so it is
 * asserted here that it does not.
 *
 * Nothing mutates the working tree: each case runs against a COPY holding only
 * what the check reads, which doubles as proof it needs no Flutter, no
 * `node_modules` and no board.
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
const COPIED = ["flutter_client/lib", "scripts/check-one-terminal.sh"];

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-terminal-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-one-terminal.sh")], { encoding: "utf8" });

const screen = (dir, name) => path.join(dir, "flutter_client", "lib", "screens", name);

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the one-terminal audit", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected a clean tree to pass:\n${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /every live surface mounts it/);
  });

  it("fails when a live surface stops mounting the terminal", () => {
    const dir = sandbox();
    const file = screen(dir, "sessions.dart");
    // The exact regression it exists for: the tiles still render, the terminal
    // is gone, and nothing else in the build says so.
    fs.writeFileSync(
      file,
      fs.readFileSync(file, "utf8").replace(/TerminalSurround\(/g, "SizedBox.shrink(")
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a surface with no terminal must fail the check");
    assert.match(run.stderr, /sessions\.dart is a live surface but mounts no terminal/);
  });

  it("fails when a screen opens a WebSocket of its own", () => {
    const dir = sandbox();
    const file = screen(dir, "sessions.dart");
    fs.appendFileSync(
      file,
      "\nvoid rogue() async {\n  await WebSocket.connect('wss://host/api/runs/1/ws');\n}\n"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a second socket must fail the check");
    assert.match(run.stderr, /a terminal socket is opened outside/);
    assert.match(run.stderr, /sessions\.dart/);
  });

  it("fails when a screen builds its own TerminalSession", () => {
    const dir = sandbox();
    const file = screen(dir, "board.dart");
    fs.appendFileSync(
      file,
      "\nfinal rogue = TerminalSession(client: client, session: runRef(1));\n"
    );

    const run = check(dir);
    assert.notEqual(run.status, 0, "a hand-built session must fail the check");
    assert.match(run.stderr, /board\.dart/);
  });

  it("does not flag a file that merely talks about the WebSocket", () => {
    const dir = sandbox();
    fs.appendFileSync(
      screen(dir, "board.dart"),
      "\n// The terminal WebSocket at /api/runs/<id>/ws — see WebSocket.connect in\n" +
        "// lib/terminal/terminal_session.dart. Not opened here.\n"
    );

    const run = check(dir);
    assert.equal(run.status, 0, `prose about the socket must not fail:\n${run.stderr}`);
  });

  it("does not flag building the WebSocket url without connecting to it", () => {
    const dir = sandbox();
    // `HostClient.resolveWs` is exactly this, and it is where the url is
    // supposed to be built.
    fs.appendFileSync(
      screen(dir, "board.dart"),
      "\nUri wsUrl(Uri base) => base.replace(scheme: 'wss');\n"
    );

    const run = check(dir);
    assert.equal(run.status, 0, `building a url must not fail:\n${run.stderr}`);
  });

  it("skips a surface whose card has not landed yet", () => {
    const dir = sandbox();
    fs.rmSync(screen(dir, "sessions.dart"));
    const run = check(dir);
    assert.equal(run.status, 0, `an absent screen is not this check's failure:\n${run.stderr}`);
  });
});
