// The `stackboard` MCP server has to START, and nothing else in the gate opens
// it: `tsc` does not read `mcp-servers/**/*.mjs`, no test imports it, and the
// only consumer is a `--mcp-config` entry handed to a live session. So a bad
// file ships, and Claude Code reports it INSIDE each terminal ("Failed to
// reconnect to stackboard: CONNECTION_CLOSED") while the host hears nothing —
// every session silently loses mark_*, pr, slack_post and jira_propose, cards
// stop advancing, and the board looks fine. One unescaped quote in a tool
// description is what did it.
//
// Spawning with stdin CLOSED is the whole check: the stdio transport exits 0 on
// EOF, so a non-zero exit is the module failing to load and stderr is the
// reason. Catches a syntax error and a missing dependency alike, which
// `node --check` would not.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DIR = path.join(REPO, "mcp-servers", "agent-state");

for (const name of fs.readdirSync(DIR).filter((f) => f.endsWith(".mjs"))) {
  test(`mcp-servers/agent-state/${name} starts and exits cleanly on stdin EOF`, () => {
    const r = spawnSync(process.execPath, [path.join(DIR, name)], {
      stdio: ["ignore", "ignore", "pipe"],
      encoding: "utf8",
      timeout: 30_000,
      cwd: REPO,
    });
    assert.equal(r.status, 0, `exit ${r.status}\n${r.stderr?.slice(0, 1500)}`);
  });
}
