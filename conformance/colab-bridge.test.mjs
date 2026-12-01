// The `colab` extension's stdio bridge (mcp-servers/colab/server.mjs). A request
// must ALWAYS get an answer carrying its id — silence hangs the agent's tool call
// for as long as the session lives — and a notification must get none.
import { test } from "node:test";
import assert from "node:assert/strict";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import { colabReply } from "../lib/colab_mcp.mjs";
import { browserOpenArgv } from "../lib/platform/client_app.mjs";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

test("a request without a usable credential is answered with an error, a notification with nothing", () => {
  const r = spawnSync(process.execPath, [path.join(REPO, "mcp-servers", "colab", "server.mjs")], {
    input: '{"jsonrpc":"2.0","method":"notifications/initialized"}\nnot json\n{"jsonrpc":"2.0","id":7,"method":"tools/list"}\n',
    env: { ...process.env, COLAB_CREDENTIALS: "/nonexistent/adc.json" },
    encoding: "utf8",
    timeout: 30_000,
  });
  assert.equal(r.status, 0, r.stderr);
  const lines = r.stdout.trim().split("\n").map((l) => JSON.parse(l));
  assert.equal(lines.length, 1);
  assert.equal(lines[0].id, 7);
  assert.match(lines[0].error.message, /Colab is not connected — no credential at \/nonexistent\/adc\.json/);
});

test("colabReply passes the server's answer through as one line and turns an HTTP failure into a JSON-RPC error", () => {
  assert.equal(colabReply(1, { status: 200, text: '{\n "jsonrpc": "2.0", "id": 1, "result": {}\n}' }), '{"jsonrpc":"2.0","id":1,"result":{}}');
  const err = JSON.parse(colabReply(2, { status: 403, text: "API not enabled" }));
  assert.equal(err.id, 2);
  assert.match(err.error.message, /HTTP 403: API not enabled/);
});

test("Connect opens the consent page with each platform's own opener", () => {
  const u = "https://accounts.google.com/o/oauth2/v2/auth?a=1&b=2";
  assert.deepEqual(browserOpenArgv("darwin", u), ["open", u]);
  assert.deepEqual(browserOpenArgv("win32", u), ["cmd", "/c", "start", "", u]);
  assert.deepEqual(browserOpenArgv("linux", u), ["xdg-open", u]);
});
