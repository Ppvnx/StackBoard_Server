/**
 * Per-task EXTENSION TOOL switches: `tool_overrides.tools` on a task, and the
 * agent-state MCP server's startup read (GET /api/v2/extensions/tools?run=)
 * that turns a task's Off into a tool the session never sees.
 *
 * The run is a bare `agent_run` row — the route only needs the run → task
 * link, not a live PTY (seedRun spawns one).
 */
import assert from "node:assert/strict";
import Database from "better-sqlite3";
import { after, before, describe, it } from "node:test";
import { DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";
import { seedTask } from "../helpers/seed.mjs";

let host;
let tool; // an enabled extension's owned tool — slack_post on a fresh board
let taskId;
let runId;

before(async () => {
  host = await startHost();
  const exts = (await api("/api/v2/extensions")).items;
  const ext = exts.find((e) => e.enabled && e.owns.mcp_tools.length);
  assert.ok(ext, "a fresh board has an enabled bundled extension that owns a tool");
  tool = ext.owns.mcp_tools[0];
  taskId = (await seedTask({ title: "tool switch" })).id;
  const db = new Database(DB_PATH);
  try {
    runId = Number(db.prepare("INSERT INTO agent_run (task_id, status) VALUES (?, 'completed')").run(taskId).lastInsertRowid);
  } finally {
    db.close();
  }
});
after(async () => {
  await stopHost(host);
});

const toolsFor = (run) => api(`/api/v2/extensions/tools${run ? `?run=${run}` : ""}`);
const patchTools = (tools) =>
  api(`/api/v2/tasks/${taskId}`, { method: "PATCH", body: JSON.stringify({ tool_overrides: { tools } }) });

describe("extension records", () => {
  it("list every tool the extension puts in sessions — what the Tools dialog offers", async () => {
    const exts = (await api("/api/v2/extensions")).items;
    for (const e of exts) {
      for (const name of e.owns.mcp_tools) assert.ok(e.tools.includes(name), `${e.id} lists ${name}`);
    }
    assert.ok(exts.find((e) => e.id === "google-flow").tools.includes("generate_image"));
  });
});

describe("tool_overrides.tools", () => {
  it("starts empty, and a task with no switches withdraws nothing extra", async () => {
    const task = await api(`/api/v2/tasks/${taskId}`);
    assert.deepEqual(task.tool_overrides.tools, {});
    assert.ok(!(await toolsFor(runId)).disabled.includes(tool));
  });

  it("Off withdraws the tool from THAT task's sessions only", async () => {
    const task = await patchTools({ [tool]: false });
    assert.deepEqual(task.tool_overrides.tools, { [tool]: false });
    assert.ok((await toolsFor(runId)).disabled.includes(tool), "the task's session drops it");
    assert.ok(!(await toolsFor(null)).disabled.includes(tool), "the board-wide answer keeps it");
  });

  it("null drops the switch back to Default (On)", async () => {
    const task = await patchTools({ [tool]: null });
    assert.deepEqual(task.tool_overrides.tools, {});
    assert.ok(!(await toolsFor(runId)).disabled.includes(tool));
  });

  it("a run that names no task gets the board-wide answer", async () => {
    await patchTools({ [tool]: false });
    assert.deepEqual(await toolsFor(999999), await toolsFor(null));
    await patchTools({ [tool]: null });
  });
});

describe("settings.tools.defaults", () => {
  const setDefaults = (defaults) =>
    api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ tools: { defaults } }) });
  after(() => setDefaults({}));

  it("a default Off withdraws the tool board-wide AND from a task with no switch", async () => {
    const settings = await setDefaults({ [tool]: { enabled: false } });
    assert.deepEqual(settings.tools.defaults[tool], { enabled: false });
    assert.ok((await toolsFor(null)).disabled.includes(tool));
    assert.ok((await toolsFor(runId)).disabled.includes(tool));
  });

  it("a task's On beats the default Off, for that task only", async () => {
    await patchTools({ [tool]: true });
    assert.ok(!(await toolsFor(runId)).disabled.includes(tool));
    assert.ok((await toolsFor(null)).disabled.includes(tool));
    await patchTools({ [tool]: null });
  });

  it("{} is every tool On again", async () => {
    await setDefaults({});
    assert.ok(!(await toolsFor(null)).disabled.includes(tool));
  });
});
