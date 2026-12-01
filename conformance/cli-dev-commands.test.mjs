/**
 * The CLI is the ONLY way this repo's gates are meant to be run (CLAUDE.md §
 * Commands) — `npm`, `npx`, `flutter` and `tsc` are not typed by hand, because
 * the shell's Node is routinely an odd major that better-sqlite3 / node-pty
 * refuse to load. That only holds if every dev task the CLI knows about is
 * actually reachable AND documented: a new DEV_TASKS row that nobody wired into
 * the switch answers `unknown command`, and one nobody put in the help is a verb
 * that exists but can't be found.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const cli = fs.readFileSync(path.join(ROOT, "cli", "stackboard.mjs"), "utf8");

const tasks = [...cli.matchAll(/^  "?([\w-]+)"?: \(root(?:, rest)?\) =>/gm)].map((m) => m[1]);
const help = cli.slice(cli.indexOf('title: "DEV"'), cli.indexOf('title: "DEV"') + 2000);

describe("stackboard dev commands", () => {
  it("knows the gates package.json exposes", () => {
    assert.deepEqual(tasks.sort(), ["build", "bundle", "gate", "ios-release", "package", "test", "typecheck"]);
  });

  it("hands bundle, package and ios-release their own flags", () => {
    // parseArgs files every `--flag` under `flags`, so `[sub, ...rest]` drops
    // them: `ios-release --no-upload` uploaded to TestFlight anyway, and
    // `package --no-notarize` notarized. These verbs must dispatch raw argv.
    const block = cli.slice(cli.indexOf('    case "bundle":'), cli.indexOf('    case "flutter":'));
    for (const verb of ["bundle", "package", "ios-release"]) assert.match(block, new RegExp(`case "${verb}":`));
    assert.match(block, /return cmdDev\(cmd, process\.argv\.slice\(process\.argv\.indexOf\(cmd\) \+ 1\)\);/);
    assert.doesNotMatch(block, /\[sub, \.\.\.rest\]/);
  });

  for (const name of tasks) {
    it(`dispatches and documents \`${name}\``, () => {
      assert.match(cli, new RegExp(`case "${name}":`), `${name} is unreachable`);
      assert.match(help, new RegExp(`\\["${name}[ "]`), `${name} is missing from DEV help`);
    });
  }

  it("never lets PATH decide which node runs a tool", () => {
    // Two routes silently resolve `node` off PATH: a `#!/usr/bin/env node`
    // shebang in node_modules/.bin, and an npm run-script's shell (npm does NOT
    // put its own Node on PATH for one — measured: nvm 22's npm runs
    // `node x.mjs` as Homebrew's v25). better-sqlite3 / node-pty are compiled
    // for the LTS that installed them, so either route on an odd major fails the
    // WHOLE suite with `NODE_MODULE_VERSION 127 … requires 141`, pointing at
    // nothing. `npm install` itself is the one legitimate npm call — it is what
    // compiles those modules, and it must stay co-located with this Node.
    for (const rel of [["scripts", "gate.mjs"], ["test", "helpers", "host.mjs"], ["cli", "stackboard.mjs"]]) {
      const src = fs.readFileSync(path.join(ROOT, ...rel), "utf8").replace(/^\s*(\/\/|\*).*$/gm, "");
      const label = rel.join("/");
      assert.doesNotMatch(src, /(?:spawn|spawnSync|spawnDetached|run)\(\s*"npm"/, `${label}: PATH npm`);
      assert.doesNotMatch(src, /"run",\s*"(?:dev|build|typecheck)"|\[\s*"test"\s*\]/, `${label}: npm run-script`);
      assert.doesNotMatch(src, /node_modules", "\.bin"/, `${label}: shebang bin`);
    }
  });

  it("routes flutter through the CLI too", () => {
    assert.match(cli, /case "flutter":/);
    assert.match(help, /\["flutter </);
  });

  it("only reaps a supervisor whose staleness persists across a re-probe", () => {
    // A healthy supervisor mid-bounce (worker recycling: SIGKILL_GRACE_MS of
    // teardown + respawn + bind, ~10s) holds no listener and reads exactly like
    // the wedged pair the reaper hunts. 2026-11-22: a `restart --build` fired
    // into another restart's recycle window reaped the live supervisor and the
    // host stayed down for the length of a full build. cmdStart must re-probe
    // staleness, after a wait, before it SIGTERMs anything.
    const start = cli.slice(cli.indexOf("async function cmdStart()"));
    const reap = start.slice(0, start.indexOf("waitPidsGone"));
    const firstProbe = reap.indexOf("staleSupervisorPids()");
    const reProbe = reap.indexOf("staleSupervisorPids()", firstProbe + 1);
    const kill = reap.indexOf('"SIGTERM"');
    assert.ok(firstProbe !== -1, "cmdStart probes staleSupervisorPids()");
    assert.ok(reProbe !== -1 && reProbe < kill, "staleness is re-probed before the SIGTERM");
    assert.match(reap.slice(firstProbe, reProbe), /await sleep\(/, "the re-probe waits out the recycle window");
  });
});
