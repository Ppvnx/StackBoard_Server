/**
 * The "Last prompt" bar holds what the session was last ASKED to do.
 *
 * Three things submit a prompt and fire `UserPromptSubmit`: the user typing,
 * StackBoard injecting on their behalf (Auto Start, an orchestrator kickoff),
 * and the HARNESS waking the agent with a `<task-notification>` block when a
 * `run_in_background` command finishes. The first two are asks and belong in
 * the bar; the third is bookkeeping nobody wrote, and it buried the real ask
 * behind a wall of tool-use ids and output paths.
 *
 * `/clear` is the other half: the conversation is gone, so the prompt that
 * described it is gone too. The managed run already dropped it; a pane on the
 * Terminal page kept showing a prompt from a session that no longer existed.
 *
 * Driven through the real hook sinks — `/api/agent-hooks/<event>?run=` for the
 * managed run, `/api/aux-hooks/<event>?aux=` for a pane — because the filter
 * and the clear each live in one half of a two-file seam, and a source pin on
 * either half alone would still let the other go dark.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { BASE_URL, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/** A real background-task notification, as the harness submits it. */
const NOTIFICATION = [
  "<task-notification>",
  "  <task-id>b8t8x6ys6</task-id>",
  "  <tool-use-id>toolu_01V7C3Lgvp138YwPUmk6cUjU</tool-use-id>",
  "  <status>completed</status>",
  '  <summary>Background command "stackboard test" completed (exit code 0)</summary>',
  "</task-notification>",
].join("\n");

/** A subagent's message back to its parent, as the harness submits it. */
const AGENT_MESSAGE = '<agent-message from="a9ddb10fd53b52243">\nShared UI is committed.\n</agent-message>';

let fixture;
let aux;

const hook = (pathname, body) =>
  fetch(`${BASE_URL}${pathname}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
  });

const taskPrompt = async () =>
  (await api(`/api/v2/tasks/${fixture.task.id}`)).last_user_prompt;
const auxPrompt = async () =>
  (await api(`/api/v2/aux-sessions/${aux.id}`)).last_user_prompt;

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "Last prompt fixture" });
  // A `shell` pane: a login shell, not an agent — but it owns the same
  // aux_session row and the same hook sink a `claude` pane does.
  aux = await api("/api/v2/aux-sessions", {
    method: "POST",
    body: JSON.stringify({ task_id: fixture.task.id, kind: "shell", label: "Last prompt pane" }),
  });
});

after(async () => {
  if (aux) await api(`/api/v2/aux-sessions/${aux.id}`, { method: "DELETE" }).catch(() => {});
  await stopHost();
});

describe("the managed run's bar", () => {
  it("shows what the user typed", async () => {
    await hook(`/api/agent-hooks/UserPromptSubmit?run=${fixture.runId}`, {
      prompt: "fix the paste wrap",
    });
    assert.equal(await taskPrompt(), "fix the paste wrap");
  });

  it("ignores the harness's background-task notification", async () => {
    await hook(`/api/agent-hooks/UserPromptSubmit?run=${fixture.runId}`, {
      prompt: NOTIFICATION,
    });
    assert.equal(
      await taskPrompt(),
      "fix the paste wrap",
      "a notification nobody wrote must leave the real ask standing"
    );
  });

  it("ignores a subagent's <agent-message>", async () => {
    await hook(`/api/agent-hooks/UserPromptSubmit?run=${fixture.runId}`, {
      prompt: AGENT_MESSAGE,
    });
    assert.equal(await taskPrompt(), "fix the paste wrap");
  });

  it("keeps the prompt through /compact — the conversation is summarized, not gone", async () => {
    await hook(`/api/agent-hooks/SessionStart?run=${fixture.runId}`, { source: "compact" });
    assert.equal(await taskPrompt(), "fix the paste wrap");
  });

  it("drops the prompt on /clear", async () => {
    await hook(`/api/agent-hooks/SessionStart?run=${fixture.runId}`, { source: "clear" });
    assert.equal(await taskPrompt(), null);
  });
});

describe("a pane's own bar", () => {
  it("shows what the user typed into the pane", async () => {
    await hook(`/api/aux-hooks/UserPromptSubmit?aux=${aux.id}`, { prompt: "refactor the parser" });
    assert.equal(await auxPrompt(), "refactor the parser");
  });

  it("ignores the harness's background-task notification", async () => {
    await hook(`/api/aux-hooks/UserPromptSubmit?aux=${aux.id}`, { prompt: NOTIFICATION });
    assert.equal(await auxPrompt(), "refactor the parser");
  });

  it("ignores a subagent's <agent-message>", async () => {
    await hook(`/api/aux-hooks/UserPromptSubmit?aux=${aux.id}`, { prompt: AGENT_MESSAGE });
    assert.equal(await auxPrompt(), "refactor the parser");
  });

  it("survives a SessionStart that is not a clear", async () => {
    await hook(`/api/aux-hooks/SessionStart?aux=${aux.id}`, { source: "resume" });
    assert.equal(await auxPrompt(), "refactor the parser");
  });

  it("drops the prompt on /clear", async () => {
    await hook(`/api/aux-hooks/SessionStart?aux=${aux.id}`, { source: "clear" });
    assert.equal(await auxPrompt(), null);
  });
});

/**
 * The Terminal page's chat panes are in-memory and die with the host, so there
 * is no row to read them back from — and spawning one would spawn a real agent,
 * which this suite never does. Pin the seam instead: the hook has to name the
 * event, the sink has to answer it off chatManager. Same three parts the
 * UserPromptSubmit half is pinned by in test/chat-resume-argv.test.mjs.
 */
describe("a chat pane's /clear seam", () => {
  const hooks = fs.readFileSync(path.join(ROOT, "hooks/chat-settings.json"), "utf8");
  const route = fs.readFileSync(path.join(ROOT, "app/api/aux-hooks/[event]/route.ts"), "utf8");
  const chat = fs.readFileSync(path.join(ROOT, "lib/chat.ts"), "utf8");

  it("posts SessionStart with the chat's own id", () => {
    assert.match(hooks, /aux-hooks\/SessionStart\?chat=\$STACKBOARD_CHAT_ID/);
  });

  it("clears only on source=clear", () => {
    assert.match(route, /event === "SessionStart" && fieldOf\(body, "source"\) === "clear"/);
    assert.match(route, /chatManager\.clearLastPrompt\(chatId\)/);
  });

  it("clears through an emit, or the open pane keeps drawing the old text", () => {
    const at = chat.indexOf("clearLastPrompt(id: number)");
    assert.ok(at > 0, "no clearLastPrompt to read");
    assert.match(chat.slice(at, at + 400), /eventBus\.emit\("chat\.changed"/);
  });
});

describe("the bar's ↑/↓ history", () => {
  it("lists one task's prompts, newest first, and scopes the total to it", async () => {
    const other = await seedFixture({ title: "Last prompt history neighbour" });
    await hook(`/api/agent-hooks/UserPromptSubmit?run=${other.runId}`, { prompt: "not mine" });
    // The /clear above dropped this task's log, so its history starts here.
    for (const prompt of ["fix the paste wrap", NOTIFICATION, AGENT_MESSAGE, "then ship it"])
      await hook(`/api/agent-hooks/UserPromptSubmit?run=${fixture.runId}`, { prompt });
    const page = await api(`/api/v2/user-prompts?task_id=${fixture.task.id}`);
    assert.deepEqual(
      page.items.map((p) => p.prompt),
      ["then ship it", "fix the paste wrap"],
      "the task's own prompts, newest first — no neighbour, no notification, no agent message"
    );
    assert.equal(page.total, 2);
  });
});
