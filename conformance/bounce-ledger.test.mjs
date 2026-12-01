// A bounce the CLI announces, and the row the client reads it from.
//
// The two halves are in different languages and cannot share a definition, so
// this is the seam: `stackboard restart|rebuild|update` registers a `bounce`
// row in the process ledger, and `readHostBounce()` in
// `flutter_client/lib/desktop/host_service.dart` matches `bounce-<pid>.json`
// and reads `verb` + `started_at` out of it. Rename either and a client watching
// a rebuild goes silent — with nothing failing anywhere else, because half of a
// rebuild is a host that is DOWN and there is no API to notice the loss on.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import { registerProcess } from "../lib/process_ledger.mjs";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DIR = fs.mkdtempSync(path.join(os.tmpdir(), "sb-bounce-"));

test("a bounce row is named and shaped the way the client parses it", () => {
  const row = registerProcess("bounce", { verb: "rebuild" }, DIR);
  const file = path.join(DIR, `bounce-${process.pid}.json`);
  assert.match(path.basename(file), /^bounce-\d+\.json$/, "the client's filename pattern");
  const record = JSON.parse(fs.readFileSync(file, "utf8"));
  assert.equal(record.verb, "rebuild");
  assert.equal(typeof record.started_at, "number", "epoch millis — the strip's clock");

  // The heartbeat: the client ignores a row that stopped being rewritten, which
  // is what keeps a SIGKILLed CLI from pinning the progress strip up forever.
  const before = fs.statSync(file).mtimeMs;
  row.update({});
  assert.ok(fs.statSync(file).mtimeMs >= before, "update() rewrites the row");

  row.unregister();
  assert.equal(fs.existsSync(file), false, "a finished bounce leaves nothing behind");
  fs.rmSync(DIR, { recursive: true, force: true });
});

test("the three bouncing verbs announce themselves", () => {
  const cli = fs.readFileSync(path.join(REPO, "cli", "stackboard.mjs"), "utf8");
  for (const verb of ["restart", "rebuild", "update"]) {
    assert.match(cli, new RegExp(`bouncing\\("${verb}"`), `\`stackboard ${verb}\` is announced`);
  }
});

// The other half of announcing a bounce: writing down what happened to it.
// A bounce STOPS the host, and the step that brings it back used to report only
// to the terminal that typed the command — so a `rebuild` that died after the
// stop left no server and no explanation (2026-10-22). The log is the evidence.
//
// Driven through the REAL CLI rather than a unit call, because the two things
// that can rot are both process-level: the trailer is written from an `exit`
// handler (sync `writeSync`, never a stream, whose queued bytes are dropped
// there) and `fail()` reaches it via `process.exit`.
test("a bounce that dies leaves its reason on disk", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "sb-bouncelog-"));
  const logs = path.join(dir, "logs");
  // A fake bundle root: repoRoot() is the CLI's own realpath, so the CLI is
  // COPIED here (a symlink would resolve back to the real tree) over a symlink
  // to the real lib/. `source` names nothing, so `rebuild` fails at the very
  // first check — before the build, before the stop. No host is touched.
  fs.mkdirSync(path.join(dir, "cli"), { recursive: true });
  fs.copyFileSync(path.join(REPO, "cli", "stackboard.mjs"), path.join(dir, "cli", "stackboard.mjs"));
  fs.symlinkSync(path.join(REPO, "lib"), path.join(dir, "lib"));
  fs.writeFileSync(path.join(dir, "bundle.json"), JSON.stringify({ source: path.join(dir, "nosuch") }));

  const { status } = spawnSync(process.execPath, [path.join(dir, "cli", "stackboard.mjs"), "rebuild"], {
    env: { ...process.env, STACKBOARD_LOGS: logs, STACKBOARD_DB: path.join(dir, "db.sqlite") },
    encoding: "utf8",
  });
  assert.equal(status, 1, "rebuild with no checkout to build from fails");

  const written = fs.readdirSync(logs).filter((f) => /^bounce-\d{8}-\d{6}\.log$/.test(f));
  assert.equal(written.length, 1, "the bounce wrote exactly one log");
  const body = fs.readFileSync(path.join(logs, written[0]), "utf8");
  assert.match(body, /=== stackboard rebuild .* \(pid \d+\) ===/, "banner names the verb");
  assert.match(body, /no checkout to rebuild from/, "the REASON it died, which only went to stderr");
  assert.match(body, /=== stackboard rebuild exited code=1 /, "trailer survives the exit handler");

  fs.rmSync(dir, { recursive: true, force: true });
});

// A dead terminal must not be able to kill a bounce. Default EPIPE behaviour on
// stdout/stderr is to THROW, and an uncaught throw between "host stopped" and
// "host started" is how a machine ends up with no server at all — the exact
// shape of the 2026-10-22 failure. Source-level, because racing a pipe close
// against a child's first write is flaky by construction.
test("a bounce survives losing its terminal", () => {
  const cli = fs.readFileSync(path.join(REPO, "cli", "stackboard.mjs"), "utf8");
  assert.match(
    cli,
    /for \(const s of \[process\.stdout, process\.stderr\]\) \{\s*s\.on\("error", \(\) => \{\}\);/,
    "stdout and stderr swallow EPIPE for the length of a bounce",
  );
});
