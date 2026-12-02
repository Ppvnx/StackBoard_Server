/**
 * The v2 realtime hub's ref-count and dispatch logic (M1-F0, D1).
 *
 * Asserted directly against `lib/v2/hub.mjs` rather than through a rendered
 * component, which is the whole reason the core is transport-free: the failures
 * that matter here are a connection opened twice, a connection closed while
 * somebody is still subscribed, and a frame delivered to the wrong resource —
 * none of which a screenshot or a render test would show you. They surface
 * months later as "the board stopped updating".
 *
 * No host, no network, no timers.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { createHub } from "../../lib/v2/hub.mjs";

/** A hub over a fake transport that records every open and close. */
function fakeHub() {
  const state = { opens: 0, closes: 0, emit: null };
  const hub = createHub((dispatch) => {
    state.opens++;
    state.emit = dispatch;
    return () => {
      state.closes++;
      state.emit = null;
    };
  });
  return { hub, state };
}

describe("v2 hub", () => {
  it("opens ONE connection however many subscribers attach", () => {
    const { hub, state } = fakeHub();
    const offs = [
      hub.subscribe("task", () => {}),
      hub.subscribe("task", () => {}),
      hub.subscribe("run", () => {}),
      hub.subscribe("card", () => {}),
    ];
    assert.equal(state.opens, 1, "four subscribers must share one connection");
    assert.equal(state.closes, 0);
    for (const off of offs) off();
  });

  it("routes a frame to the handlers for that resource, and to no others", () => {
    const { hub, state } = fakeHub();
    const tasks = [];
    const cards = [];
    hub.subscribe("task", (f) => tasks.push(f));
    hub.subscribe("task", (f) => tasks.push(f));
    hub.subscribe("card", (f) => cards.push(f));

    state.emit("task", { resource: "task", id: 7 });
    assert.deepEqual(
      tasks.map((f) => f.id),
      [7, 7],
      "both task subscribers see the frame"
    );
    assert.deepEqual(cards, [], "the card subscriber must not see a task frame");

    state.emit("card", { resource: "card", id: 9, project_id: 3 });
    assert.equal(cards.length, 1);
    assert.equal(cards[0].project_id, 3);
  });

  it("drops a frame for a resource nobody subscribed to", () => {
    const { hub, state } = fakeHub();
    const seen = [];
    hub.subscribe("task", (f) => seen.push(f));
    state.emit("notification", { resource: "notification", id: 1 });
    assert.deepEqual(seen, []);
  });

  it("closes the connection on the LAST unsubscribe, not the first", () => {
    const { hub, state } = fakeHub();
    const a = hub.subscribe("task", () => {});
    const b = hub.subscribe("run", () => {});
    a();
    assert.equal(state.closes, 0, "one subscriber is still attached");
    b();
    assert.equal(state.closes, 1);
  });

  it("reopens when a subscriber comes back after the connection closed", () => {
    const { hub, state } = fakeHub();
    hub.subscribe("task", () => {})();
    assert.equal(state.closes, 1);
    const seen = [];
    hub.subscribe("task", (f) => seen.push(f));
    assert.equal(state.opens, 2, "a fresh subscription needs a fresh connection");
    state.emit("task", { id: 1 });
    assert.equal(seen.length, 1, "the reopened connection is wired to the new handler");
  });

  it("survives a double unsubscribe — StrictMode calls a cleanup twice", () => {
    const { hub, state } = fakeHub();
    const a = hub.subscribe("task", () => {});
    hub.subscribe("run", () => {});
    a();
    a();
    assert.equal(
      state.closes,
      0,
      "the second call must not decrement the count out from under the run subscriber"
    );
  });

  it("keeps dispatching when one handler throws", () => {
    const { hub, state } = fakeHub();
    const seen = [];
    hub.subscribe("task", () => {
      throw new Error("a component blew up mid-handler");
    });
    hub.subscribe("task", (f) => seen.push(f));
    state.emit("task", { id: 4 });
    assert.deepEqual(
      seen.map((f) => f.id),
      [4],
      "the second subscriber must still hear the frame"
    );
  });

  it("lets a handler unsubscribe itself from inside its own call", () => {
    const { hub, state } = fakeHub();
    const seen = [];
    const off = hub.subscribe("task", (f) => {
      seen.push(f.id);
      off();
    });
    hub.subscribe("task", (f) => seen.push(`b${f.id}`));
    state.emit("task", { id: 1 });
    state.emit("task", { id: 2 });
    assert.deepEqual(seen, [1, "b1", "b2"]);
  });
});
