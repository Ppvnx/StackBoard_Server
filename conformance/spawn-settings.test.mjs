// lib/spawn_settings: what a live session was spawned with vs the settings now —
// the `restart_for` the terminal warns on and a /clear restarts for.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { restartFor, restartOnClear, spawnSettingsChanged, spawnSnapshot } from "../lib/spawn_settings.ts";

const base = {
  terminal: { remote_control: true, fullscreen: true, scrollback_rows: 1000 },
  token_saving: { cache_1h: false, clear_context_on_plan_accept: false, auto_continue_at_usage_limit: false, afk_timeout_sec: 270 },
  codex: { web_search: "default", reasoning_summary: "default" },
  agy: { remote_control: true, fullscreen: true, terminal_sandbox: false },
};
const withPatch = (group, patch) => ({ ...base, [group]: { ...base[group], ...patch } });

describe("spawn settings", () => {
  it("a current session needs no restart; a changed knob is named by its card title", () => {
    const snap = spawnSnapshot(base, "claude");
    assert.deepEqual(restartFor(snap, base), []);
    assert.deepEqual(restartFor(snap, withPatch("terminal", { remote_control: false })), ["Remote Control"]);
  });

  it("only the session's own harness counts", () => {
    const claude = spawnSnapshot(base, "claude");
    const agy = spawnSnapshot(base, "agy");
    const agyOff = withPatch("agy", { remote_control: false });
    assert.deepEqual(restartFor(claude, agyOff), [], "an agy knob never asks a Claude session to restart");
    assert.deepEqual(restartFor(agy, agyOff), ["Remote Control"]);
  });

  it("a run from before the column (null) or a garbled one is never stale", () => {
    assert.deepEqual(restartFor(null, base), []);
    assert.deepEqual(restartFor("{nope", base), []);
  });

  it("a /clear restarts a changed run, and a Claude run from before the column", () => {
    const snap = spawnSnapshot(base, "claude");
    assert.equal(restartOnClear(snap, base, "claude"), false, "current: the clear stays in place");
    assert.equal(restartOnClear(snap, withPatch("terminal", { remote_control: false }), "claude"), true);
    assert.equal(restartOnClear(null, base, "claude"), true, "unknown spawn settings: restart once to stamp them");
    assert.equal(restartOnClear(null, base, "codex"), false, "Codex's clear lands on the next submit — never eat it");
  });

  it("a /clear restarts a Claude run an older host build spawned, but never names it in restart_for", () => {
    const stamp = (build) => JSON.stringify({ ...JSON.parse(spawnSnapshot(base, "claude")), _build: build });
    assert.equal(restartOnClear(stamp("b1"), base, "claude", "b1"), false, "same build: stays in place");
    assert.equal(restartOnClear(stamp("b0"), base, "claude", "b1"), true, "rebuilt since the spawn");
    assert.deepEqual(restartFor(stamp("b0"), base), [], "a rebuild is not a setting — no amber row");
    const unstamped = JSON.stringify({ ...JSON.parse(spawnSnapshot(base, "claude")), _build: undefined });
    assert.equal(restartOnClear(unstamped, base, "claude", "b1"), true, "spawned before the stamp: restart once");
    assert.equal(restartOnClear(stamp("b0"), base, "claude", null), false, "no build to compare (dev): never");
    assert.equal(restartOnClear(stamp("b0"), base, "codex", "b1"), false, "Codex's clear lands on the next submit");
  });

  it("only a spawn-time setting change nudges the terminals", () => {
    assert.equal(spawnSettingsChanged(base, withPatch("terminal", { scrollback_rows: 2000 })), false);
    assert.equal(spawnSettingsChanged(base, withPatch("codex", { web_search: "live" })), true);
  });
});
