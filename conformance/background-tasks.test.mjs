/**
 * Background tasks: the two hook halves that record them, and the two v2 routes
 * that serve them.
 *
 * Claude Code has no hook for background work, so this feature is assembled out
 * of two signals that are each half a lifecycle — `PostToolUse` on a
 * `run_in_background` Bash (the start, and the only one that arrives mid-turn)
 * and the `Stop` payload's `background_tasks` list (the live set, whose ABSENCE
 * is the only completion signal there is). The assertions below are mostly
 * about that seam: that a start is visible before any Stop, that a Stop with a
 * shorter list finishes what it dropped, and that a Stop with NO list at all
 * (an older Claude Code, or Codex) finishes nothing.
 *
 * The log path is the other measured thing. `resolveOutputPath` scans the
 * session dirs under the project slug rather than deriving the session segment,
 * because a resumed or `/clear`ed session adopts the previous one's output root
 * — so the test builds a tree whose session dir is named for an id the caller
 * never passes, which is exactly the case a derivation gets wrong.
 */
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

const json = (body) => ({
  method: "POST",
  headers: { "content-type": "application/json" },
  body: JSON.stringify(body),
});

let fixture;
let hookCwd;

/** Claude Code's real per-uid temp root — the thing the resolver derives. */
const CLAUDE_TMP_ROOT = path.join(fs.realpathSync("/tmp"), `claude-${process.getuid?.() ?? 0}`);

/** Lay down `<root>/<slug(cwd)>/<session>/tasks/<bg>.output` for a cwd that
 *  belongs to this test run alone, and return the cwd + a cleanup. */
function seedOutputTree(bgIds, { session = "adopted-from-an-earlier-session" } = {}) {
  const cwd = path.join(os.tmpdir(), `sb-bgtask-${process.pid}-${Math.random().toString(36).slice(2)}`);
  const dir = path.join(CLAUDE_TMP_ROOT, cwd.replace(/[^a-zA-Z0-9]/g, "-"), session, "tasks");
  fs.mkdirSync(dir, { recursive: true });
  for (const [bgId, content] of Object.entries(bgIds)) {
    fs.writeFileSync(path.join(dir, `${bgId}.output`), content);
  }
  return {
    cwd,
    dir,
    cleanup: () =>
      fs.rmSync(path.join(CLAUDE_TMP_ROOT, cwd.replace(/[^a-zA-Z0-9]/g, "-")), {
        recursive: true,
        force: true,
      }),
  };
}

const list = async () =>
  (await api(`/api/v2/tasks/${fixture.task.id}/background-tasks`)).items;

const byId = async (bgId) => (await list()).find((t) => t.bg_id === bgId);

let tree;

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "Background tasks fixture" });
  // The output files a started task's row will resolve to. `b-subagent` gets
  // none on purpose — a subagent writes no `.output` and must still record.
  tree = seedOutputTree({ "b-build": "compiling…\n", "b-suite": "1 passing\n" });
  hookCwd = tree.cwd;
});

after(async () => {
  tree?.cleanup();
  await stopHost();
});

describe("recording from the hooks", () => {
  it("records a backgrounded Bash the moment it starts, before any Stop", async () => {
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/PostToolUse?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        tool_name: "Bash",
        tool_input: { command: "npm run build", description: "Build", run_in_background: true },
        tool_response: { stdout: "", stderr: "", backgroundTaskId: "b-build" },
      })
    );
    assert.equal(res.status, 200);

    const row = await byId("b-build");
    assert.ok(row, "a started background task must be visible with no Stop in between");
    assert.equal(row.command, "npm run build");
    assert.equal(row.description, "Build");
    assert.equal(row.status, "running");
    assert.equal(row.finished, false);
    assert.equal(row.has_log, true, "its .output file was on disk at start");
  });

  it("ignores a foreground Bash", async () => {
    await fetch(
      `${BASE_URL}/api/agent-hooks/PostToolUse?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        tool_name: "Bash",
        tool_input: { command: "ls", run_in_background: false },
        tool_response: { stdout: "a\nb\n" },
      })
    );
    const rows = await list();
    assert.equal(rows.length, 1, "only the backgrounded command is a background task");
  });

  it("adopts a task that Stop reports but PostToolUse never did", async () => {
    // Auto-backgrounded on timeout, or a subagent — neither passes through the
    // Bash tool_response, so Stop's list is where they first appear.
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        background_tasks: [
          { id: "b-build", type: "shell", status: "running", command: "npm run build", description: "Build" },
          { id: "b-suite", type: "shell", status: "running", command: "npm test", description: "Suite" },
          { id: "b-subagent", type: "subagent", status: "running", description: "Explore" },
        ],
      })
    );
    assert.equal(res.status, 200);

    const rows = await list();
    assert.deepEqual(
      rows.map((t) => t.bg_id).sort(),
      ["b-build", "b-subagent", "b-suite"]
    );
    const sub = rows.find((t) => t.bg_id === "b-subagent");
    assert.equal(sub.type, "subagent");
    assert.equal(sub.has_log, false, "a subagent writes no .output file");
  });

  it("finishes what a later Stop's list no longer carries", async () => {
    await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        background_tasks: [
          { id: "b-suite", type: "shell", status: "running", command: "npm test" },
        ],
      })
    );

    assert.equal((await byId("b-build")).finished, true, "dropped from the list ⇒ done");
    assert.equal((await byId("b-subagent")).finished, true);
    assert.equal((await byId("b-suite")).finished, false, "still in flight");
  });

  it("treats a Stop with no background_tasks field as no news, not as silence", async () => {
    // A Codex session, or a Claude Code too old to send it. Reading `undefined`
    // as an empty list would mark every in-flight task complete.
    await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({ cwd: hookCwd, stop_hook_active: false })
    );
    assert.equal((await byId("b-suite")).finished, false, "b-suite must still be running");
  });

  it("keeps a terminal status the list reports itself", async () => {
    await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        background_tasks: [
          { id: "b-suite", type: "shell", status: "killed", command: "npm test" },
        ],
      })
    );
    const row = await byId("b-suite");
    assert.equal(row.status, "killed");
    assert.equal(row.finished, true);
  });

  it("refuses to resolve a log for an id that is a path", async () => {
    // The id names a file under a directory we build by string concatenation,
    // so a traversal must die at the id, not at the filesystem.
    await fetch(
      `${BASE_URL}/api/agent-hooks/PostToolUse?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        tool_name: "Bash",
        tool_input: { command: "cat /etc/passwd", run_in_background: true },
        tool_response: { backgroundTaskId: "../../../../etc/passwd" },
      })
    );
    const row = (await list()).find((t) => t.bg_id === "../../../../etc/passwd");
    assert.ok(row, "the row is still recorded — it is the LOG that must not resolve");
    assert.equal(row.has_log, false);
  });

  it("settles a task the moment its <task-notification> comes back, with no Stop", async () => {
    // SB-263: two deploys exited 0 mid-turn, the turn then ended on a usage
    // limit (StopFailure, no list), and the rows read `running` for hours.
    for (const bg of ["b-deploy", "b-other"]) {
      await fetch(
        `${BASE_URL}/api/agent-hooks/PostToolUse?run=${fixture.runId}`,
        json({
          cwd: hookCwd,
          tool_name: "Bash",
          tool_input: { command: `deploy ${bg}`, run_in_background: true },
          tool_response: { backgroundTaskId: bg },
        })
      );
    }
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/UserPromptSubmit?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        prompt:
          "<task-notification>\n<task-id>b-deploy</task-id>\n<status>completed</status>\n" +
          "<summary>Background command \"Deploy\" completed (exit code 0)</summary>\n</task-notification>",
      })
    );
    assert.equal(res.status, 200);
    assert.equal((await byId("b-deploy")).finished, true, "its notification said completed");
    assert.equal((await byId("b-other")).finished, false, "a task the prompt did not name is untouched");
  });
});

describe("terminating", () => {
  /** Spawned holders, killed in `after` so a failed terminate cannot leave a
   *  process spinning for the rest of the session. */
  const holders = [];
  after(() => {
    for (const child of holders) {
      try {
        process.kill(-child.pid, "SIGKILL");
      } catch {
        /* already gone — which is what the test wanted */
      }
    }
  });

  /** A stand-in for Claude Code's own background shell: its own process group,
   *  holding the task's `.output` file open for writing — which is the ONLY
   *  handle the terminate path has, since no pid is ever reported to a hook. */
  function spawnHolder(bgId) {
    const file = path.join(tree.dir, `${bgId}.output`);
    const out = fs.openSync(file, "a");
    const child = spawn("/bin/sh", ["-c", 'while :; do echo tick; sleep 1; done'], {
      detached: true, // its own process group — what makes kill(-pgid) meaningful
      stdio: ["ignore", out, out],
    });
    fs.closeSync(out);
    child.unref();
    holders.push(child);
    return child;
  }

  const alive = (pid) => {
    try {
      process.kill(pid, 0);
      return true;
    } catch {
      return false;
    }
  };

  it("kills the process group writing the log, and says it signalled", async () => {
    const child = spawnHolder("b-live");
    await fetch(
      `${BASE_URL}/api/agent-hooks/PostToolUse?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        tool_name: "Bash",
        tool_input: { command: "sleep forever", run_in_background: true },
        tool_response: { backgroundTaskId: "b-live" },
      })
    );
    assert.equal((await byId("b-live")).has_log, true, "the holder's file must be found");

    const res = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/terminate`,
      json({ bg_id: "b-live" })
    );
    assert.equal(res.status, 200);
    const body = await res.json();
    assert.equal(body.outcome, "signalled");
    assert.equal(body.task.status, "killed");
    assert.equal(body.task.finished, true);

    // The point of the feature: the process is actually gone.
    for (let i = 0; i < 40 && alive(child.pid); i++) {
      await new Promise((r) => setTimeout(r, 50));
    }
    assert.equal(alive(child.pid), false, "SIGTERM must have reached the group");
    assert.equal((await byId("b-live")).status, "killed");
  });

  it("settles a task nothing is writing any more as already finished", async () => {
    // `b-suite`'s file exists but no process holds it — exactly the state of a
    // command that exited between the page rendering and the button being
    // pressed. That is not a failure and must not report a kill.
    await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        background_tasks: [{ id: "b-suite", type: "shell", status: "running" }],
      })
    );
    assert.equal((await byId("b-suite")).finished, false, "precondition: running");

    const res = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/terminate`,
      json({ bg_id: "b-suite" })
    );
    assert.equal(res.status, 200);
    const body = await res.json();
    assert.equal(body.outcome, "already_finished");
    assert.equal(body.task.status, "completed");
  });

  it("refuses a task that wrote no log, and 404s an unknown id", async () => {
    // A RUNNING subagent: `b-subagent` was finished by an earlier Stop, and a
    // finished task settles before the no-log check is ever reached.
    await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        background_tasks: [{ id: "b-sub2", type: "subagent", status: "running", description: "Explore" }],
      })
    );
    assert.equal((await byId("b-sub2")).has_log, false, "precondition: no log");

    const noLog = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/terminate`,
      json({ bg_id: "b-sub2" })
    );
    assert.equal(noLog.status, 400, "there is no process to find without a log");

    const unknown = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/terminate`,
      json({ bg_id: "nope" })
    );
    assert.equal(unknown.status, 404);
  });
});

describe("the log route", () => {
  it("serves the output file of a recorded task", async () => {
    const log = await api(
      `/api/v2/tasks/${fixture.task.id}/background-tasks/log?bg=b-build`
    );
    assert.equal(log.bg_id, "b-build");
    assert.equal(log.content, "compiling…\n");
    assert.equal(log.truncated, false);
    assert.ok(log.size > 0);
  });

  it("404s a task that has no log, and one that does not exist", async () => {
    const noLog = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/log?bg=b-subagent`
    );
    assert.equal(noLog.status, 404);

    const noRow = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/log?bg=nope`
    );
    assert.equal(noRow.status, 404);
  });

  it("400s without a bg id", async () => {
    const res = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/background-tasks/log`
    );
    assert.equal(res.status, 400);
  });
});

describe("what running means", () => {
  it("serves a monitor Claude Code lists as running as `watching`", async () => {
    // An artifact's live-updates watch is listed `running` for the whole life of
    // the session. It is armed, not executing.
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        background_tasks: [
          {
            id: "b-watch",
            type: "monitor",
            status: "running",
            description: "live updates for artifact https://claude.ai/code/artifact/x",
          },
          { id: "b-sub2", type: "subagent", status: "running", description: "Explore" },
        ],
      })
    );
    assert.equal(res.status, 200);
    const watch = await byId("b-watch");
    assert.equal(watch.status, "watching");
    assert.equal(watch.finished, false);
    assert.equal((await byId("b-sub2")).status, "running", "a subagent is real work");
  });

  it("does not hold the run 'working' for a watch alone — the agent is idle", async () => {
    // The ready ping is what a Stop with no live work produces. A watch is not
    // live work: before this, every artifact-publishing session was held
    // "working" for good and the Token-Saving sweep nudged it to check a
    // background task that did not exist.
    const stopped = async () =>
      (await api(`/api/v2/notifications?task_id=${fixture.task.id}&limit=500`)).items.filter(
        (n) => n.type === "session_stopped"
      ).length;
    const before = await stopped();
    const res = await fetch(
      `${BASE_URL}/api/agent-hooks/Stop?run=${fixture.runId}`,
      json({
        cwd: hookCwd,
        stop_hook_active: false,
        // A title of its own, or the hub's 30 s same-title dedup eats the row.
        session_title: "watch-only",
        background_tasks: [
          {
            id: "b-watch",
            type: "monitor",
            status: "running",
            description: "live updates for artifact https://claude.ai/code/artifact/x",
          },
        ],
      })
    );
    assert.equal(res.status, 200);
    assert.equal(await stopped(), before + 1, "a watch alone is an idle agent: it gets its ready ping");
  });

  it("settles every open row when the session ends — no Stop follows an exit", async () => {
    const res = await fetch(`${BASE_URL}/api/v2/runs/${fixture.runId}/stop`, json({}));
    assert.equal(res.status, 200);
    const deadline = Date.now() + 10_000;
    let watch = await byId("b-watch");
    while (!watch.finished && Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 100));
      watch = await byId("b-watch");
    }
    assert.equal(watch.finished, true, "the watch died with its session");
    assert.equal((await byId("b-sub2")).finished, true);
  });
});

// Pinned as source: lib/auto_compact can't be imported outside Next, and the
// sweep only visits LIVE PTYs. The Stop that sets bg_task_at also holds the run
// "working" (markRunWorking + idle repaints), so a bare working fence skipped
// every run the nudge exists for — SB-392 sat 30m on two live tasks, never nudged.
describe("bg-task-check nudge", () => {
  it("is not fenced by the working state its own Stop opened", () => {
    const src = fs.readFileSync(new URL("../lib/auto_compact.ts", import.meta.url), "utf8");
    const sweep = src.slice(src.indexOf("export function sweepBgTaskCheck"));
    assert.match(sweep, /parkedOnBgTask\(runId\) \? ptyManager\.getBufferState\(runId\)\.inputLocked : isFenced\(runId\)/);
    assert.doesNotMatch(sweep.slice(0, sweep.indexOf("void wake(")), /if \(isFenced\(runId\)\) continue;/);
  });

  // The sweep then asks isAutoStartBusy, whose working check had no carve-out:
  // SB-413 parked 40m on a Workflow, never nudged.
  it("is not read as busy by the Auto Start gate either", () => {
    const src = fs.readFileSync(new URL("../lib/auto_start_gate.ts", import.meta.url), "utf8");
    assert.match(src, /workingRunIds\(\)\.includes\(runId\) && !parkedOnBgTask\(runId\)\) return true;/);
  });
});
