/**
 * Done closes the card's hub rows.
 *
 * A "PR Merged" / "CI Failed" / "agent is waiting" row is a thing to click
 * about a card that is still in flight. Once the card reaches Done (or
 * Obsolete) there is nothing left to do about it, so the rows resolve
 * themselves instead of leaving a permanent bell on a finished task. The
 * resolve hangs off `task.column_changed`, which EVERY move emits — board
 * drag, API, judge, poller — so this covers all of them.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { moveTask, seedNotification, seedTask } from "./helpers/seed.mjs";

const readAt = async (id) =>
  (await api("/api/v2/notifications?limit=500")).items.find((n) => n.id === id)?.read_at;

before(async () => {
  await startHost();
  // Also the install point: GET /api/v2/notifications wires the subscribers if
  // boot-time restore hasn't.
  await api("/api/v2/notifications?limit=1");
});

after(async () => {
  await stopHost();
});

describe("a task reaching a terminal column", () => {
  it("resolves its unread notifications", async () => {
    const task = await seedTask({ title: "Done resolves notifications" });
    const row = seedNotification({ taskId: task.id });
    assert.equal(await readAt(row.id), null);

    await moveTask(task.id, "in_review");
    assert.equal(await readAt(row.id), null, "a non-terminal move resolves nothing");

    await moveTask(task.id, "done");
    assert.ok(await readAt(row.id), "Done left the row unread");
  });

  it("leaves other tasks' rows alone", async () => {
    const mine = await seedTask({ title: "Untouched by a neighbour's Done" });
    const row = seedNotification({ taskId: mine.id });
    const other = await seedTask({ title: "The neighbour" });
    await moveTask(other.id, "done");
    assert.equal(await readAt(row.id), null);
  });
});
