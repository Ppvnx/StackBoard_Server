/**
 * Answering an AskUserQuestion un-parks the card — the same move a typed reply
 * makes, from wherever the lane currently sits.
 *
 * The bug this pins: only `awaiting_feedback` moved, so a card the judge or the
 * Manager had put in `awaiting_user_action` stayed there for the whole turn the
 * answer kicked off. The Focus queue reads the COLUMN (`lib/priority.ts`
 * WORKING_COLUMNS), so the row went on claiming at score 95 that it needed the
 * user while its agent was visibly working.
 *
 * The exception is a card whose stage its DISPATCHER owns: an orchestrator
 * child parked in one of the four gated columns stays put, because verifier
 * serialization keys on `pending_done` + a live session and a stage agent parks
 * a card when it needs a human the cascade cannot provide.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { BASE_URL, DB_PATH, api, startHost, stopHost } from "./helpers/host.mjs";
import { moveTask, seedFixture } from "./helpers/seed.mjs";

let fixture;

const answered = (runId) =>
  fetch(`${BASE_URL}/api/agent-hooks/PostToolUse?run=${runId}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({
      tool_name: "AskUserQuestion",
      tool_input: { questions: [{ question: "which way?" }] },
      tool_response: { answer: "that way" },
    }),
  });

const columnOf = async (taskId) => (await api(`/api/v2/tasks/${taskId}`)).column_id;

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "AskUserQuestion fixture" });
});

after(async () => {
  await stopHost();
});

describe("answering a question puts the card back to work", () => {
  it("un-parks awaiting_user_action — the lane the Manager parks", async () => {
    await moveTask(fixture.task.id, "awaiting_user_action");
    assert.equal((await answered(fixture.runId)).status, 200);
    assert.equal(await columnOf(fixture.task.id), "in_progress");
  });

  it("still un-parks awaiting_feedback, the lane the question itself sets", async () => {
    await moveTask(fixture.task.id, "awaiting_feedback");
    assert.equal((await answered(fixture.runId)).status, 200);
    assert.equal(await columnOf(fixture.task.id), "in_progress");
  });

  it("leaves an orchestrator child in the stage its dispatcher owns", async () => {
    const child = await seedFixture({ title: "a card under a project" });
    await moveTask(child.task.id, "awaiting_user_action");
    // `task.orchestrator` has no write route — dispatch owns it — so it is
    // stamped the way seedNotification writes its row.
    const db = new Database(DB_PATH);
    try {
      db.prepare(`UPDATE task SET orchestrator = ? WHERE id = ?`).run(
        JSON.stringify({ kind: "child", stage: "building" }),
        child.task.id
      );
    } finally {
      db.close();
    }

    assert.equal((await answered(child.runId)).status, 200);
    assert.equal(await columnOf(child.task.id), "awaiting_user_action");
  });
});

// A permission dialog blocks the turn on the human just like a question, so
// it parks the card in Awaiting Answers; the run's next hook (the answer let
// the turn go on) puts it back.
describe("a permission dialog parks the card like a question", () => {
  const hook = (event, runId, body) =>
    fetch(`${BASE_URL}/api/agent-hooks/${event}?run=${runId}`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(body),
    });

  it("parks on the prompt and un-parks on the next hook", async () => {
    const f = await seedFixture({ title: "permission fixture" });
    await hook("Notification", f.runId, { notification_type: "permission_prompt", message: "Claude needs your permission to use Bash" });
    assert.equal(await columnOf(f.task.id), "awaiting_feedback");
    await hook("PostToolUse", f.runId, { tool_name: "Bash", tool_input: { command: "ls" }, tool_response: {} });
    assert.equal(await columnOf(f.task.id), "in_progress");
  });

  it("does not un-park a card nobody's permission dialog parked", async () => {
    const f = await seedFixture({ title: "parked elsewhere" });
    await moveTask(f.task.id, "awaiting_feedback");
    await hook("PostToolUse", f.runId, { tool_name: "Bash", tool_input: { command: "ls" }, tool_response: {} });
    assert.equal(await columnOf(f.task.id), "awaiting_feedback");
  });
});
