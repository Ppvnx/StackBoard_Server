// Which probe verdicts are worth announcing (lib/status_flip.mjs).
//
// The emit itself cannot be pinned end-to-end — the suite shares one host, so
// whether a given file's probe is the first to learn a verdict depends on which
// sibling ran first. The RULE can be, and it is the rule that decides whether a
// broken `stackboard` MCP server fences every terminal on the round that finds
// it, and whether a job running every five minutes is silent in between.
import { test } from "node:test";
import assert from "node:assert/strict";
import { flippedChecks } from "../lib/status_flip.mjs";

const round = (...checks) => new Map(checks.map((c) => [c.id, c]));

test("a verdict nobody has probed is a change", () => {
  assert.deepEqual(
    flippedChecks(new Map(), [{ id: "stackboard-mcp", ok: false }]),
    [{ id: "stackboard-mcp", ok: false }],
    "the overlay must appear on the FIRST round that finds the server broken"
  );
});

test("the same verdict again is not", () => {
  assert.deepEqual(
    flippedChecks(round({ id: "stackboard-mcp", ok: true }), [{ id: "stackboard-mcp", ok: true }]),
    [],
    "at */5 * * * * an unconditional emit would be the whole stream"
  );
});

test("both directions of a real flip are announced", () => {
  assert.deepEqual(
    flippedChecks(round({ id: "stackboard-mcp", ok: true }), [{ id: "stackboard-mcp", ok: false }]),
    [{ id: "stackboard-mcp", ok: false }],
    "it broke"
  );
  assert.deepEqual(
    flippedChecks(round({ id: "stackboard-mcp", ok: false }), [{ id: "stackboard-mcp", ok: true }]),
    [{ id: "stackboard-mcp", ok: true }],
    "it recovered — and the fence has to come down on its own"
  );
});

test("a moved detail with a held verdict says nothing", () => {
  // The MCP probe's detail carries the failing line, so editing a still-broken
  // file would otherwise re-fence every live terminal for a cosmetic change.
  assert.deepEqual(
    flippedChecks(round({ id: "stackboard-mcp", ok: false, detail: "line 892" }), [
      { id: "stackboard-mcp", ok: false, detail: "line 951" },
    ]),
    []
  );
});

test("only the probes that moved, out of a whole round", () => {
  assert.deepEqual(
    flippedChecks(round({ id: "git", ok: true }, { id: "gh", ok: true }), [
      { id: "git", ok: true },
      { id: "gh", ok: false },
      { id: "jira", ok: false },
    ]),
    [{ id: "gh", ok: false }, { id: "jira", ok: false }],
    "a refresh=1 round must not announce the probes that held"
  );
});
