/**
 * Every agent run StackBoard makes is logged and tracked — and stays so.
 *
 * The runs come in three shapes, each with a durable record: a SESSION
 * (`ptyManager.start` → `agent_run`, role-stamped), a MANAGER (`lib/manager.ts`
 * → `manager_run`, lib/manager_run_log) and a ONE-SHOT (`runOneshotAgent`, or
 * `runOneShot` / `streamAgent`, whose `agentId` is REQUIRED → `oneshot_run`,
 * lib/oneshot_log). What this file pins is that nothing reaches a model or a
 * launcher AROUND those records: a one-shot that forgets to name its agent, a
 * third LLM backend caller, or a new spawner that starts a `claude` nobody
 * lists. Source scans — no host, no node_modules, no board.
 *
 * The spawner lists are exact in BOTH directions, so a spawner that is removed
 * fails too: the list is the record of what each one writes, and a stale entry
 * is a claim about a file that no longer exists.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/** Every file under `dirs` with one of `exts`, repo-relative, sorted. */
function walk(dirs, exts) {
  const out = [];
  const visit = (dir) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      if (entry.name === "node_modules" || entry.name.startsWith(".")) continue;
      const full = path.join(dir, entry.name);
      if (entry.isDirectory()) visit(full);
      else if (exts.some((e) => entry.name.endsWith(e))) out.push(path.relative(REPO_ROOT, full));
    }
  };
  for (const d of dirs) visit(path.join(REPO_ROOT, d));
  return out.sort();
}
const read = (rel) => fs.readFileSync(path.join(REPO_ROOT, rel), "utf8");

/** The two one-shot runners live here; a call INSIDE this file is the runner. */
const RUNNER = "lib/llm.ts";
/** Where the LLM backends may be named. */
const BACKEND_CALLERS = ["lib/llm.ts", "lib/llm_backends.ts", "lib/oneshot_agent.ts"];

/**
 * Every file that turns a launcher into a process (`buildLaunch`), and the
 * record each one writes. Adding a spawner means adding its row here — with
 * what tracks it.
 */
const LAUNCHER_SPAWNERS = {
  "lib/pty.ts": "agent_run (createRun) — every task session, role-stamped for an agent",
  "lib/manager.ts": "manager_run (lib/manager_run_log) — every Manager, spawn to exit",
  "lib/llm.ts": "oneshot_run (lib/oneshot_log) — agentId is required, so always",
  "lib/llm_backends.ts": "oneshot_run via runOneshotAgent (lib/oneshot_agent)",
  "lib/aux_sessions.ts": "aux_session rows — the user's own extra panes, not an agent",
  "lib/chat.ts": "the Toolbox's ad-hoc chat — the user's own, in-memory, not an agent",
};

/** Every file that imports node-pty directly, likewise. */
const PTY_IMPORTERS = {
  "lib/manager.ts": "manager_run — see LAUNCHER_SPAWNERS",
  "lib/chat.ts": "the Toolbox chat — see LAUNCHER_SPAWNERS",
  "lib/terminal.ts": "the Toolbox's login shells — no model, not an agent",
  "lib/setup_token.ts": "`claude setup-token` — a credential prompt, not an agent",
  "scripts/pty-daemon.mjs": "the daemon that hosts every agent_run PTY",
};

describe("every agent run is logged", () => {
  const sources = walk(["lib", "app"], [".ts"]);

  it("names its agent at every runOneShot / streamAgent call", () => {
    const unnamed = [];
    let calls = 0;
    for (const file of sources) {
      if (file === RUNNER) continue;
      const text = read(file);
      for (const m of text.matchAll(/\b(runOneShot|streamAgent)\(\{/g)) {
        calls++;
        // The call's argument object: up to its closing `})`.
        const end = text.indexOf("})", m.index);
        const args = text.slice(m.index, end === -1 ? undefined : end);
        if (!/\bagentId\s*:/.test(args)) unnamed.push(`${file}: ${m[1]}`);
      }
    }
    assert.ok(calls >= 6, `the scan found only ${calls} call site(s) — is the pattern still right?`);
    assert.deepEqual(
      unnamed,
      [],
      "a one-shot that names no agentId is never logged — pass the agent's id:\n" +
        unnamed.map((u) => `  ${u}`).join("\n")
    );
  });

  it("stamps a role on every agent-driven session", () => {
    // A session run reaches the Agents page's Runs tab through `role=any`, so a
    // null role is the USER's own session — an agent spawned without one does
    // its work unlisted. `agentMcpIds(<def>)` is the tell that a spawn is an
    // agent's rather than the user's: it mounts that agent's MCP servers.
    const unstamped = [];
    let spawns = 0;
    for (const file of sources) {
      const text = read(file);
      for (const m of text.matchAll(/ptyManager\.start\(/g)) {
        const lineStart = text.lastIndexOf("\n", m.index) + 1;
        if (/^\s*(\*|\/\/)/.test(text.slice(lineStart, m.index))) continue; // a mention in prose
        let depth = 0;
        let j = m.index + m[0].length - 1;
        for (; j < text.length; j++) {
          if (text[j] === "(") depth++;
          else if (text[j] === ")" && --depth === 0) break;
        }
        const args = text.slice(m.index, j + 1);
        if (!args.includes("agentMcpIds(")) continue; // the user's own session
        spawns++;
        if (!/\brole\s*:/.test(args)) {
          unstamped.push(`${file}:${text.slice(0, m.index).split("\n").length}`);
        }
      }
    }
    assert.ok(spawns >= 10, `the scan found only ${spawns} agent spawn(s) — is the pattern still right?`);
    assert.deepEqual(
      unstamped,
      [],
      "an agent session with no role never appears on Agents → Runs — pass the agent's role:\n" +
        unstamped.map((u) => `  ${u}`).join("\n")
    );
  });

  it("reaches the LLM backends only through the two runners", () => {
    const strays = [];
    for (const file of sources) {
      if (BACKEND_CALLERS.includes(file)) continue;
      if (/\b(callVia(Api|Cli|OpenAi)|via(Api|Cli|OpenAi))\s*\(/.test(read(file))) strays.push(file);
    }
    assert.deepEqual(strays, [], "a model called around the runners is a run nobody logs");
  });

  it("spawns a launcher only from the listed, tracked spawners", () => {
    const actual = sources.filter((f) => /\bbuildLaunch\(/.test(read(f)));
    assert.deepEqual(
      actual,
      Object.keys(LAUNCHER_SPAWNERS).sort(),
      "the set of files calling buildLaunch changed — list the new one with what tracks it, or drop the stale entry"
    );
  });

  it("imports node-pty only from the listed spawners", () => {
    const actual = walk(["lib", "scripts"], [".ts", ".mjs"]).filter((f) =>
      /from\s+["']node-pty["']/.test(read(f))
    );
    assert.deepEqual(actual, Object.keys(PTY_IMPORTERS).sort());
  });
});
