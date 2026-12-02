/**
 * Which notifications are filed as an action item, and what the item says
 * (lib/notification_item.mjs). Pure, so it needs no host.
 */
import test from "node:test";
import assert from "node:assert/strict";
import { notificationItem } from "../lib/notification_item.mjs";

const base = { type: "extension", notificationId: 41, title: "MemEcho is not working — vault unreachable" };

test("a card-less notification becomes an `other` item that names it", () => {
  assert.deepEqual(notificationItem(base), {
    kind: "other",
    title: "MemEcho is not working — vault unreachable",
    detail: "",
    source: "notification",
    source_ref: "41",
    source_link: null,
  });
});

test("one about a card, or already announcing an item, folds there instead", () => {
  assert.equal(notificationItem({ ...base, taskId: 7 }), null);
  assert.equal(notificationItem({ ...base, actionItemId: 3 }), null);
});

test("the Test button is never filed", () => {
  assert.equal(notificationItem({ ...base, type: "test" }), null);
});

test("a producer's fix replaces the title and carries what to do", () => {
  const item = notificationItem({
    ...base,
    fix: { title: "Get MemEcho working again ", detail: " Open Extensions. ", link: "/extensions" },
  });
  assert.equal(item.title, "Get MemEcho working again");
  assert.equal(item.detail, "Open Extensions.");
  assert.equal(item.source_link, "/extensions");
});
