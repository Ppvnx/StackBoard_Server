// A Terminal-page chat (lib/chat.ts stamps STACKBOARD_CHAT_ID) belongs to no
// task, so the stackboard MCP server must hand it only the task-free tools —
// a mark_* there would resolve the chat's cwd to a task and move its card.
import { test } from "node:test";
import assert from "node:assert/strict";
import { join } from "node:path";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js";

async function toolNames(env) {
  const transport = new StdioClientTransport({
    command: process.execPath,
    args: [join(process.cwd(), "mcp-servers/agent-state/server.mjs")],
    // Port 9 refuses at once: no extensions fetched, the static set registers.
    env: { ...process.env, HOOK_BASE_URL: "http://127.0.0.1:9", ...env },
  });
  const client = new Client({ name: "test", version: "1" });
  await client.connect(transport);
  try {
    return (await client.listTools()).tools.map((t) => t.name).sort();
  } finally {
    await client.close();
  }
}

test("a chat session gets only the task-free tools", async () => {
  assert.deepEqual(await toolNames({ STACKBOARD_CHAT_ID: "1" }), ["email_post", "slack_post"]);
});

test("a task session still gets the task tools", async () => {
  const names = await toolNames({ STACKBOARD_CHAT_ID: "" });
  for (const n of ["mark_pending_done", "pr", "slack_post"]) assert.ok(names.includes(n), n);
});
