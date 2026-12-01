/**
 * "Recently processed": `GET /api/v2/priority` serves the last rows to LEAVE
 * the queue as `recent`, newest first, capped at three (lib/priority
 * `noteProcessed`) — and a row that comes back is no longer one of them.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { seedActionItem } from "./helpers/seed.mjs";

const queue = () => api("/api/v2/priority");
const inRecent = (q, id) => q.recent.find((r) => r.kind === "action_item" && r.ref_id === id);

before(async () => {
  await startHost();
});

after(async () => {
  await stopHost();
});

describe("recently processed", () => {
  it("lists a row once it has left the queue, and only the newest three", async () => {
    const items = [seedActionItem(), seedActionItem(), seedActionItem(), seedActionItem()];
    const first = await queue();
    for (const item of items) {
      assert.ok(first.items.some((r) => r.kind === "action_item" && r.ref_id === item.id));
      assert.ok(!inRecent(first, item.id), "a row still on the list is not processed");
    }

    for (const item of items) {
      await api(`/api/v2/action-items/${item.id}/dismiss`, { method: "POST" });
      await queue(); // each read is what notices the row left
    }

    // The test host is shared with files running concurrently, so assert
    // only what holds whatever else leaves the list meanwhile.
    const q = await queue();
    assert.ok(q.recent.length <= 3, "recent is capped at three");
    const at = q.recent.map((r) => r.processed_at);
    assert.deepEqual(at, [...at].sort((a, b) => b - a), "newest first");
    assert.ok(!inRecent(q, items[0].id), "three newer removals push the oldest off");
    const row = inRecent(q, items[3].id);
    assert.ok(row, "the latest removal is listed");
    assert.equal(row.title, items[3].title);
    assert.ok(row.processed_at > 1e12, "processed_at is epoch ms on the wire");
  });

  it("drops a row that comes back onto the list", async () => {
    const item = seedActionItem();
    await queue();
    await api(`/api/v2/action-items/${item.id}/dismiss`, { method: "POST" });
    assert.ok(inRecent(await queue(), item.id));

    await api(`/api/v2/action-items/${item.id}/undismiss`, { method: "POST" });
    const q = await queue();
    assert.ok(q.items.some((r) => r.kind === "action_item" && r.ref_id === item.id));
    assert.ok(!inRecent(q, item.id), "a row back on the list is not processed");
  });
});
