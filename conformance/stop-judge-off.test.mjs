/**
 * An idle Stop never strands a card in In Progress — even with the Judge off.
 *
 * The judge flow's failure sink (lib/actions `runResolveLane`) parks a stop it
 * cannot classify in awaiting_user_action. That sink lived INSIDE the flow, so
 * disabling the Judge agent took it with it: every stop sat in in_progress with
 * nothing in Focus once its "Session Stopped" ping was read. The Stop hook now
 * applies the same park when the board has the Judge off — but leaves a task
 * whose Judge is explicitly Off alone (the orchestrator's epic and keeper).
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

const json = (method, body) => ({
  method,
  headers: { "content-type": "application/json" },
  body: JSON.stringify(body),
});

const stop = (runId) => api(`/api/agent-hooks/Stop?run=${runId}`, json("POST", { stop_hook_active: false }));
const task = (id) => api(`/api/v2/tasks/${id}`);

describe("Stop with the Judge off", () => {
  before(async () => {
    await startHost();
    await api("/api/v2/agents/judge", json("PATCH", { enabled: false }));
  });
  after(async () => {
    await api("/api/v2/agents/judge", json("PATCH", { enabled: true }));
    await stopHost();
  });

  it("parks a Default-judge card in awaiting_user_action", async () => {
    const f = await seedFixture({ title: "judge-off default" });
    await stop(f.runId);
    const t = await task(f.task.id);
    assert.equal(t.column_id, "awaiting_user_action");
    assert.equal(t.judge_last_source, "auto");
  });

  it("leaves a card whose Judge is explicitly Off in in_progress", async () => {
    const f = await seedFixture({ title: "judge-off explicit" });
    await api(`/api/v2/tasks/${f.task.id}`, json("PATCH", { judge_mode: "off" }));
    await stop(f.runId);
    assert.equal((await task(f.task.id)).column_id, "in_progress");
  });
});

// Runs after the block above re-enables the Judge.
describe("Stop with a live background task", () => {
  before(async () => {
    await startHost();
  });
  after(async () => {
    await stopHost();
  });

  it("is not judged — the card stays in in_progress", async () => {
    const f = await seedFixture({ title: "judge bg live" });
    await api(
      `/api/agent-hooks/Stop?run=${f.runId}`,
      json("POST", {
        stop_hook_active: false,
        background_tasks: [{ id: "b1", type: "shell", status: "running", command: "psql -f q.sql" }],
      })
    );
    assert.equal((await task(f.task.id)).column_id, "in_progress");
  });
});
