/**
 * The project KEEPER contract.
 *
 * Every orchestrator project gets one standing babysitter session on its own
 * board task. The failure it exists for is silent: the automatic monitor only
 * repairs failures it can NAME, so anything else parks the project until a human
 * happens to look. The keeper is that human, as an agent.
 *
 * These are static checks — the wiring, not the behaviour — because spawning a
 * real keeper means spawning a real `claude` PTY. What they pin is the set of
 * mistakes that would make a keeper quietly useless: a kickoff whose `/goal`
 * never fires, a keeper that outlives the project it watches, one that eats a
 * worktree, or one nothing ever respawns after a restart.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const read = (f) => readFileSync(join(root, f), "utf8");
const prompts = read("lib/orchestratorPrompts.ts");
const orchestrator = read("lib/orchestrator.ts");
const resume = read("lib/orchestrator_resume.ts");
const agents = read("lib/agents.ts");

/** The body of `syncKeeperTask`, up to its closing brace at column 0. */
const syncBody = (() => {
  const start = orchestrator.indexOf("export function syncKeeperTask");
  assert.ok(start > 0, "syncKeeperTask should exist in lib/orchestrator.ts");
  const rest = orchestrator.slice(start);
  return rest.slice(0, rest.indexOf("\n}\n"));
})();

describe("orchestrator keeper", () => {
  it("drives the keeper with a /goal so its session never idles", () => {
    // Without the `/goal`, the session answers once and sits idle forever — a
    // watchdog that watches nothing. The command must open the message: Claude
    // Code only treats a leading slash as a command.
    assert.ok(
      prompts.includes("export const KEEPER_KICKOFF_TEMPLATE = `/goal "),
      "the keeper kickoff must START with /goal — anywhere else it is literal text"
    );
  });

  it("keeps the goal to one line", () => {
    // `/goal` re-injects its text as a reminder on EVERY turn, so every word here
    // is paid for over and over. The keeper does not need to be told where the
    // board is: it runs in the repo root with StackBoard's CLAUDE.md and memory,
    // and has the `stackboard` CLI and MCP server. Role, boundaries and the
    // recovery recipe belong in the system prompt, which is stated once.
    const body = prompts.slice(
      prompts.indexOf("KEEPER_KICKOFF_TEMPLATE = `") + "KEEPER_KICKOFF_TEMPLATE = `".length
    );
    const goal = body.slice(0, body.indexOf("`;"));
    assert.equal(goal.includes("\n"), false, "the keeper's goal must stay a single line");
    assert.ok(goal.length < 120, `the goal is ${goal.length} chars — it is re-injected every turn`);
  });

  it("supplies every var its kickoff template asks for", () => {
    // renderKickoff ships an unknown {var} VERBATIM into the agent's first turn.
    const template = prompts.slice(prompts.indexOf("KEEPER_KICKOFF_TEMPLATE"));
    const vars = new Set(
      [...template.slice(0, template.indexOf("`;")).matchAll(/\{([a-z0-9_]+)\}/g)].map((m) => m[1])
    );
    assert.ok(vars.size > 0, "the kickoff should be parameterized by project");
    for (const v of vars) {
      assert.ok(
        new RegExp(`\\b${v}:`).test(syncBody),
        `kickoff references {${v}} but syncKeeperTask never supplies it`
      );
    }
  });

  it("is a real, editable agent builtin", () => {
    assert.ok(agents.includes('builtin: "keeper"'), "keeper should be a builtin agent");
    assert.ok(
      agents.includes("KEEPER_SYSTEM_PROMPT") && agents.includes("KEEPER_KICKOFF_TEMPLATE"),
      "the keeper agent should carry both its system prompt and its kickoff"
    );
  });

  it("never builds or decides — it only unsticks", () => {
    // The whole point is a babysitter, not a 25th worker. If the system prompt
    // stops saying so, a keeper will happily start implementing cards itself.
    const sys = prompts.slice(
      prompts.indexOf("KEEPER_SYSTEM_PROMPT"),
      prompts.indexOf("KEEPER_KICKOFF_TEMPLATE")
    );
    assert.ok(/never implement a card/i.test(sys), "the keeper must not build cards");
    assert.ok(
      /never answer a product\/design decision/i.test(sys),
      "the keeper must not answer for the user — decisions are theirs"
    );
    assert.ok(
      /never merge the project's final/i.test(sys),
      "the final feature→default merge is the user's one gate; the keeper must not take it"
    );
  });

  it("runs in the repo root, never its own worktree", () => {
    // A keeper reads state and drives the API. A per-keeper checkout would be
    // pure disk cost — the same disk the worktree GC exists to reclaim.
    assert.ok(
      /useWorktree:\s*false/.test(syncBody),
      "the keeper's workspace must opt out of a worktree"
    );
  });

  it("stands the keeper down once the project is Done or Stopped", () => {
    // A `/goal` session left running on a finished project burns tokens forever.
    assert.ok(
      /meta\.status !== "done" && !meta\.stopped/.test(syncBody),
      "syncKeeperTask should stop the keeper for a done or stopped project"
    );
    assert.ok(
      /ptyManager\.stop\(/.test(syncBody),
      "standing down must actually kill the session, not just move the card"
    );
  });

  it("respawns a keeper the monitor finds dead", () => {
    // Sessions die: a restart, a crash, jetsam. Nothing else would ever bring
    // the keeper back, and its absence is invisible.
    assert.ok(
      resume.includes("syncKeeperTask"),
      "the monitor should sync keepers every pass"
    );
    // ...and it must run OUTSIDE the isCascadeActive gate, or a keeper could
    // never be created for a discovery-stage project nor stood down for a
    // stopped one — the two cases that gate excludes.
    const monitor = resume.slice(resume.indexOf("export function installOrchestratorMonitor"));
    assert.ok(
      monitor.indexOf("syncKeeperTask") < monitor.indexOf("if (!isCascadeActive(meta)) continue;"),
      "keeper sync must run before the isCascadeActive gate"
    );
  });

  it("survives a round trip through parseOrchestrator", () => {
    // parseOrchestrator rebuilds the project blob field by field, so a field it
    // does not name is silently dropped on every READ. This one cost two live
    // keepers before it was caught: syncKeeperTask could never see the keeper it
    // had already made, so every monitor pass minted another task and another
    // PTY. The audit/attempt counters above carry the same warning for the same
    // reason.
    const parse = orchestrator.slice(orchestrator.indexOf("export function parseOrchestrator"));
    const projectBranch = parse.slice(parse.indexOf('kind: "project",'), parse.indexOf("\n}\n"));
    assert.ok(
      projectBranch.includes("keeperTaskId"),
      "parseOrchestrator drops keeperTaskId — the keeper would be re-created on every read"
    );
  });

  it("gives every new project a keeper", () => {
    const create = orchestrator.slice(orchestrator.indexOf("export async function createProject"));
    assert.ok(
      create.slice(0, create.indexOf("\n}\n")).includes("syncKeeperTask"),
      "createProject should spawn the project's keeper"
    );
  });

  it("surfaces the keeper to the tab so it can render its terminal", () => {
    assert.ok(
      /keeperTaskId:\s*\n?\s*meta\.keeperTaskId/.test(orchestrator),
      "getProject should expose keeperTaskId (null when the task is gone)"
    );
    // M1-F22 retired app/api/orchestrator/projects/[id]; the project resource is
    // /api/v2/projects/{id}, and its presenter is where the wire shape is built.
    const present = read("app/api/v2/projects/present.ts");
    assert.ok(
      present.includes("keeper_run_id"),
      "the project resource should expose the keeper's live run"
    );
  });
});
