// The Claude Stop hook must survive a host bounce. `stackboard restart` leaves
// :8442 refusing connections for ~8s; a Stop landing in that window used to be a
// single `curl || true` that was dropped, so the judge never ran and the card sat
// in In Progress with no action item (task #466, 2026-11-22). The hook now
// retries while — and only while — curl can't connect (exit 7: the host never saw
// the request, so a retry can't double-run the judge).
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createServer } from "node:http";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { resolveHooksConfig } from "../lib/platform/hooks.mjs";

const HOOKS_DIR = fileURLToPath(new URL("../hooks", import.meta.url));
const settings = JSON.parse(readFileSync(`${HOOKS_DIR}/settings.json`, "utf8"));
const stopCommand = settings.hooks.Stop[0].hooks[0].command;
// What a Windows session runs instead: exec form through hooks/post-hook.mjs,
// which must keep the retry (it used to drop the Stop hook entirely there).
const winStop = resolveHooksConfig("win32", settings, HOOKS_DIR).hooks.Stop[0].hooks[0];

const FORMS = [
  ["POSIX shell", (env) => spawn("sh", ["-c", stopCommand], { env })],
  ["win32 exec form", (env) => spawn(process.execPath, winStop.args, { env })],
];

describe("Claude Stop hook", () => {
  for (const [form, run] of FORMS) it(`${form}: delivers the payload once the host comes back from a bounce`, async () => {
    const probe = createServer();
    await new Promise((r) => probe.listen(0, "127.0.0.1", r));
    const port = probe.address().port;
    await new Promise((r) => probe.close(r)); // the host is "down"

    const payload = JSON.stringify({ session_id: "s", transcript_path: "/t.jsonl", note: "it's \"quoted\"" });
    const child = run({ ...process.env, HOOK_BASE_URL: `http://127.0.0.1:${port}`, STACKBOARD_RUN_ID: "42" });
    child.stdin.end(payload);

    const seen = [];
    const host = createServer((req, res) => {
      let body = "";
      req.on("data", (c) => (body += c));
      req.on("end", () => {
        seen.push({ url: req.url, body });
        res.end("{}");
      });
    });
    await new Promise((r) => setTimeout(r, 2500)); // the bounce
    await new Promise((r) => host.listen(port, "127.0.0.1", r));

    const code = await new Promise((r) => child.on("exit", r));
    host.close();
    assert.equal(code, 0, "a Stop hook exiting non-zero would block Claude from stopping");
    assert.deepEqual(seen, [{ url: "/api/agent-hooks/Stop?run=42", body: payload }]);
  });
});
