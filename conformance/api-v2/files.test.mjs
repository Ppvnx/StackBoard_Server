/**
 * The v2 files group (Toolbox › Tools › Files): share → list → content →
 * delete, over the live wire. A 2xx here IS the schema assertion.
 */
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { startHost, stopHost } from "../helpers/host.mjs";

let host;
let dir;
before(async () => {
  host = await startHost();
  dir = mkdtempSync(join(tmpdir(), "sb-files-"));
});
after(async () => {
  await stopHost(host);
  rmSync(dir, { recursive: true, force: true });
});

const call = async (method, path, body) => {
  const res = await fetch(`${host.baseUrl}${path}`, {
    method,
    headers: body === undefined ? undefined : { "content-type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  return { status: res.status, json: await res.json() };
};

/** Run a cron job now and wait it out (409 = its own schedule beat us to it). */
const runCron = async (key) => {
  const job = (await call("GET", "/api/v2/cron-jobs")).json.items.find((j) => j.key === key);
  const { status } = await call("POST", `/api/v2/cron-jobs/${job.id}/run`);
  assert.ok(status === 200 || status === 409, `could not start ${key}: ${status}`);
  for (let i = 0; i < 100; i++) {
    if ((await call("GET", "/api/v2/cron-jobs")).json.items.find((j) => j.id === job.id)?.last_status !== "running") return;
    await new Promise((r) => setTimeout(r, 100));
  }
};

describe("/api/v2/files", () => {
  it("links a file, serves its bytes, re-shares in place and forgets it", async () => {
    writeFileSync(join(dir, "plan.md"), "# Plan\n");
    const shared = await call("POST", "/api/v2/files", { path: "plan.md", cwd: dir, note: "check it" });
    assert.equal(shared.status, 200);
    assert.equal(shared.json.path, join(dir, "plan.md"));
    assert.equal(shared.json.kind, "markdown");
    assert.equal(shared.json.size, 7);
    assert.equal(shared.json.task_id, null);
    const id = shared.json.id;

    const content = await fetch(`${host.baseUrl}/api/v2/files/${id}/content`);
    assert.equal(content.status, 200);
    assert.equal(await content.text(), "# Plan\n");

    // One row per path: sharing again updates it rather than adding one.
    const again = await call("POST", "/api/v2/files", { path: join(dir, "plan.md"), title: "v2" });
    assert.equal(again.json.id, id);
    assert.equal(again.json.title, "v2");
    const list = await call("GET", "/api/v2/files");
    assert.equal(list.json.items.filter((f) => f.path === join(dir, "plan.md")).length, 1);

    // Gone from disk: the row stays, size null, content 404.
    rmSync(join(dir, "plan.md"));
    const listed = (await call("GET", "/api/v2/files")).json.items.find((f) => f.id === id);
    assert.equal(listed.size, null);
    assert.equal((await fetch(`${host.baseUrl}/api/v2/files/${id}/content`)).status, 404);

    assert.deepEqual((await call("DELETE", `/api/v2/files/${id}`)).json, { deleted: true });
    assert.equal((await call("DELETE", `/api/v2/files/${id}`)).status, 404);
  });

  it("tells text from binary when the extension says nothing", async () => {
    writeFileSync(join(dir, "out.log"), "hello\n");
    writeFileSync(join(dir, "blob.bin"), Buffer.from([1, 0, 2]));
    assert.equal((await call("POST", "/api/v2/files", { path: join(dir, "out.log") })).json.kind, "text");
    assert.equal((await call("POST", "/api/v2/files", { path: join(dir, "blob.bin") })).json.kind, "other");
  });

  it("files ONE notification + review item per pending share, and removal dismisses it", async () => {
    writeFileSync(join(dir, "song.mp3"), "ID3");
    const { json: file } = await call("POST", "/api/v2/files", { path: join(dir, "song.mp3"), title: "Theme" });
    assert.equal(file.kind, "audio");
    const link = `/tools?tab=files&file=${file.id}`;
    const items = async () => (await call("GET", "/api/v2/action-items")).json.items.filter((i) => i.source_link === link);
    const [item] = await items();
    assert.equal(item.status, "pending");
    assert.equal(item.title, "Review Theme");
    assert.equal(item.source, "notification");
    const notes = (await call("GET", "/api/v2/notifications")).json.items.filter((n) => n.title === "Review Theme");
    assert.equal(notes.length, 1);

    await call("POST", "/api/v2/files", { path: join(dir, "song.mp3"), title: "Theme" }); // re-share while pending
    assert.equal((await items()).length, 1);

    await call("DELETE", `/api/v2/files/${file.id}`);
    assert.deepEqual((await items()).map((i) => i.status), ["dismissed"]);
  });

  it("closes the review item once the file is gone from disk, on the session sweep", async () => {
    writeFileSync(join(dir, "draft-2.jpg"), "x");
    const { json: file } = await call("POST", "/api/v2/files", { path: join(dir, "draft-2.jpg") });
    const item = async () =>
      (await call("GET", "/api/v2/action-items")).json.items.find((i) => i.source_link === `/tools?tab=files&file=${file.id}`);
    await runCron("builtin:session-sweep");
    assert.equal((await item()).status, "pending", "a file still on disk stays asked about");

    rmSync(join(dir, "draft-2.jpg"));
    await runCron("builtin:session-sweep");
    assert.equal((await item()).status, "dismissed");
    assert.equal((await call("GET", "/api/v2/files")).json.items.find((f) => f.id === file.id).size, null, "the row stays");
  });

  it("is never offered to a remote (SSH) session — the standalone twin has no share_file", () => {
    const twin = readFileSync(new URL("../../mcp-servers/agent-state/server.standalone.mjs", import.meta.url), "utf8");
    assert.doesNotMatch(twin, /name: "(share_file|generate_image)"/);
  });

  it("refuses a path that is not a file", async () => {
    assert.equal((await call("POST", "/api/v2/files", { path: join(dir, "nope.png") })).status, 400);
    assert.equal((await call("POST", "/api/v2/files", { path: dir })).status, 400);
  });
});
