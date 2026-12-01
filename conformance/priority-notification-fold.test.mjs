/**
 * A notification that ANNOUNCES an action item folds into that item's row.
 *
 * The SSO keeper files both for one Okta outage: the item, which carries the
 * act ("Sign in to Okta"), and the hub row that says so. Listed separately,
 * Focus showed the announcement as a row whose only click was Mark read,
 * beside the row that could actually fix it. So the announcement is counted on
 * the item — and read when the item is answered, or it unfolds straight back
 * into the Mark-read row this removed.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { seedActionItem, seedNotification } from "./helpers/seed.mjs";

const rows = async () => (await api("/api/v2/priority")).items;
const readAt = async (id) =>
  (await api("/api/v2/notifications?limit=500")).items.find((n) => n.id === id)?.read_at;
const listed = (all, id) => all.some((r) => r.kind === "notification" && r.ref_id === id);

before(async () => {
  await startHost();
  await api("/api/v2/notifications?limit=1"); // the subscriber install point
});

after(async () => {
  await stopHost();
});

describe("an announcement with an action item behind it", () => {
  it("is counted on the item's row, not listed beside it", async () => {
    const item = seedActionItem();
    const plain = seedNotification();
    const said = seedNotification({ actionItemId: item.id });

    const all = await rows();
    const itemRow = all.find((r) => r.kind === "action_item" && r.ref_id === item.id);
    assert.ok(itemRow, "the pending item is not on the queue at all");
    assert.equal(itemRow.unread, 1, "the announcement was not folded into the item");
    assert.ok(!listed(all, said.id), "the announcement was listed as a second row");
    assert.ok(listed(all, plain.id), "an unlinked task-less row must still be its own");
  });

  it("is read once the item is answered", async () => {
    const item = seedActionItem();
    const said = seedNotification({ actionItemId: item.id });
    assert.equal(await readAt(said.id), null);

    await api(`/api/v2/action-items/${item.id}/dismiss`, { method: "POST" });

    assert.ok(await readAt(said.id), "answering the item left its announcement unread");
    assert.ok(!listed(await rows(), said.id), "it unfolded back into a Mark-read row");
  });
});
