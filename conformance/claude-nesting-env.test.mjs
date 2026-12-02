import test from "node:test";
import assert from "node:assert/strict";
import {
  CLAUDE_NESTING_ENV_VARS,
  stripClaudeNesting,
} from "../lib/claude_nesting_env.mjs";

// The daemon spawns every local agent session with a scrubbed env so the child
// is a top-level `claude` and persists its transcript (ABC-1060). If this list
// or the strip drifts, the leak comes back silently — hence the pin.

test("stripClaudeNesting removes every nesting marker, keeps everything else", () => {
  const env = {
    CLAUDECODE: "1",
    CLAUDE_CODE_CHILD_SESSION: "1",
    CLAUDE_CODE_SESSION_ID: "abc",
    CLAUDE_CODE_ENTRYPOINT: "cli",
    CLAUDE_CODE_SSE_PORT: "1234",
    PATH: "/usr/bin",
    GH_TOKEN: "keep-me",
    TERM: "xterm-256color",
  };
  const out = stripClaudeNesting(env);
  assert.equal(out, env, "strips in place and returns the same object");
  for (const k of CLAUDE_NESTING_ENV_VARS) {
    assert.ok(!(k in env), `${k} should be stripped`);
  }
  assert.equal(env.PATH, "/usr/bin");
  assert.equal(env.GH_TOKEN, "keep-me");
  assert.equal(env.TERM, "xterm-256color");
});

test("stripClaudeNesting is a safe no-op on a clean env and on nullish", () => {
  const clean = { PATH: "/usr/bin" };
  assert.deepEqual(stripClaudeNesting(clean), { PATH: "/usr/bin" });
  assert.equal(stripClaudeNesting(undefined), undefined);
  assert.equal(stripClaudeNesting(null), null);
});

test("the list still covers the vars Claude Code sets to mark a nested session", () => {
  // Guards against a partial list: every one of these makes `claude` treat the
  // session as a child. Update deliberately if Claude Code adds/renames one.
  for (const k of [
    "CLAUDECODE",
    "CLAUDE_CODE_CHILD_SESSION",
    "CLAUDE_CODE_SESSION_ID",
    "CLAUDE_CODE_ENTRYPOINT",
    "CLAUDE_CODE_SSE_PORT",
  ]) {
    assert.ok(CLAUDE_NESTING_ENV_VARS.includes(k), `${k} must be scrubbed`);
  }
});

test("an inherited AWS_PROFILE/AWS_REGION is dropped only when blank", () => {
  const blanked = { AWS_PROFILE: "", AWS_REGION: "", PATH: "/usr/bin" };
  assert.deepEqual(stripClaudeNesting(blanked), { PATH: "/usr/bin" });
  const real = { AWS_PROFILE: "sa-main-team-elevated", AWS_REGION: "us-east-1" };
  assert.deepEqual(stripClaudeNesting({ ...real }), real);
});
