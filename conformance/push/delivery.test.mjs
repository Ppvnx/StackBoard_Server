/**
 * M3-F9 (D7) — the delivery decisions, asserted with no network and no clock.
 *
 * `lib/push_delivery.mjs` is the half of the FCM path that has real behaviour to
 * get wrong: which payload goes out (and that BOTH channels send the same one),
 * which failure means a device is dead, and whether the grace window's timer
 * should still buzz a phone when it fires. It takes its transport as an
 * argument — the `lib/platform/` idiom — so every one of those is checkable
 * here with a fake sender instead of a Firebase project nobody on this machine
 * has.
 *
 * The rest of the path (an unconfigured host stays inert, a muted category
 * sends nothing, the routes round-trip a token) is asserted over HTTP in
 * test/api-v2/integrations.test.mjs, against the real host.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import {
  fanOutFcm,
  fcmData,
  notDelivered,
  pushPayload,
  stillUnread,
  tokenInvalid,
} from "../../lib/push_delivery.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");

/** One hub row, shaped as `lib/notifications.ts` hands it over. */
const ROW = {
  id: 91,
  task_id: 7,
  run_id: 12,
  type: "pr_merged",
  title: "PR Merged: Acme/config#215",
  created_at: 1779000000,
  read_at: null,
  orchestratorProjectId: null,
  action_item_id: null,
};

const device = (id, token) => ({ id, token });
const ok = () => ({ ok: true, code: null });
const dead = () => ({ ok: false, code: "messaging/registration-token-not-registered" });

describe("the notification payload", () => {
  it("carries what the client reads, plus the deep link's fields", () => {
    assert.deepEqual(pushPayload(ROW), {
      id: 91,
      title: "PR Merged: Acme/config#215",
      type: "pr_merged",
      taskId: 7,
      orchestratorProjectId: null,
      actionItemId: null,
    });
  });

  it("carries the orchestrator project a card notification opens to", () => {
    // A notification whose task IS a project epic opens /orchestrator, not the
    // task page — M3-F10's deep link cannot tell the two apart without this.
    const payload = pushPayload({ ...ROW, task_id: 40, orchestratorProjectId: 40 });
    assert.equal(payload.orchestratorProjectId, 40);
  });

  it("carries the action item a row opens to", () => {
    assert.equal(pushPayload({ ...ROW, task_id: null, action_item_id: 5 }).actionItemId, 5);
  });

  it("survives a task-less row", () => {
    assert.equal(pushPayload({ ...ROW, task_id: null }).taskId, null);
  });

  it("is what lib/fcm.ts sends — the one builder, no inlined copy", () => {
    // Web Push was removed with the React UI, so FCM is the only channel. The
    // guarantee is structural: it builds its payload with the shared builder
    // rather than its own object literal, so a later edit cannot fork the shape.
    const source = fs.readFileSync(path.join(REPO_ROOT, "lib/fcm.ts"), "utf8");
    assert.match(
      source,
      /import \{[^}]*\bpushPayload\b[^}]*\} from "\.\/push_delivery\.mjs"/s,
      `lib/fcm.ts must build its payload with pushPayload, not its own object`
    );
    assert.match(source, /pushPayload\(/, `lib/fcm.ts must actually call it`);
  });

  it("stringifies every value for FCM's data block, null as empty", () => {
    assert.deepEqual(fcmData(pushPayload(ROW)), {
      id: "91",
      title: "PR Merged: Acme/config#215",
      type: "pr_merged",
      taskId: "7",
      orchestratorProjectId: "",
      actionItemId: "",
    });
  });
});

describe("which failures mean a device is dead", () => {
  it("prunes only on FCM's two token-specific codes", () => {
    assert.equal(tokenInvalid("messaging/registration-token-not-registered"), true);
    assert.equal(tokenInvalid("messaging/invalid-registration-token"), true);
  });

  it("keeps a working device through a quota trip, a 5xx or a bad message", () => {
    for (const code of [
      "messaging/server-unavailable",
      "messaging/internal-error",
      "messaging/invalid-argument",
      "messaging/message-rate-exceeded",
      "messaging/third-party-auth-error",
      null,
      undefined,
    ]) {
      assert.equal(tokenInvalid(code), false, `${code} must not unregister a live phone`);
    }
  });
});

describe("the fan-out", () => {
  it("sends once per registered token and reports each one", async () => {
    const devices = [device(1, "token-aaaaaaaaaaaa"), device(2, "token-bbbbbbbbbbbb")];
    const calls = [];
    const result = await fanOutFcm({
      devices,
      payload: pushPayload(ROW),
      send: async (tokens, payload) => {
        calls.push({ tokens, payload });
        return tokens.map(ok);
      },
      prune: () => assert.fail("nothing failed, so nothing may be pruned"),
    });

    assert.equal(calls.length, 1, "one multicast, not one call per token");
    assert.deepEqual(calls[0].tokens, ["token-aaaaaaaaaaaa", "token-bbbbbbbbbbbb"]);
    assert.deepEqual(calls[0].payload, pushPayload(ROW), "the shared payload, unaltered");
    assert.equal(result.configured, true);
    assert.equal(result.results.length, 2, "exactly one result per registered token");
    assert.deepEqual(
      result.results.map((r) => [r.device_id, r.ok, r.pruned, r.error]),
      [
        [1, true, false, null],
        [2, true, false, null],
      ]
    );
    for (const r of result.results) {
      assert.equal(r.token_tail.length, 12, "the tail only — a token is a capability");
    }
  });

  it("prunes the dead token's row and leaves the others alone", async () => {
    const devices = [
      device(1, "token-aaaaaaaaaaaa"),
      device(2, "token-bbbbbbbbbbbb"),
      device(3, "token-cccccccccccc"),
    ];
    const pruned = [];
    const result = await fanOutFcm({
      devices,
      payload: pushPayload(ROW),
      send: async (tokens) => tokens.map((t) => (t === "token-bbbbbbbbbbbb" ? dead() : ok())),
      prune: (d) => pruned.push(d.id),
    });

    assert.deepEqual(pruned, [2], "only the token FCM called dead");
    assert.deepEqual(
      result.results.map((r) => [r.device_id, r.ok, r.pruned]),
      [
        [1, true, false],
        [2, false, true],
        [3, true, false],
      ]
    );
    assert.equal(result.results[1].error, "messaging/registration-token-not-registered");
  });

  it("prunes nothing when the failure is about the send, not the device", async () => {
    const pruned = [];
    const result = await fanOutFcm({
      devices: [device(1, "token-aaaaaaaaaaaa"), device(2, "token-bbbbbbbbbbbb")],
      payload: pushPayload(ROW),
      send: async (tokens) => tokens.map(() => ({ ok: false, code: "messaging/server-unavailable" })),
      prune: (d) => pruned.push(d.id),
    });
    assert.deepEqual(pruned, [], "a 5xx must not unregister a working phone");
    assert.deepEqual(result.results.map((r) => r.ok), [false, false]);
  });

  it("fails every token and prunes nothing when the transport itself throws", async () => {
    const pruned = [];
    const result = await fanOutFcm({
      devices: [device(1, "token-aaaaaaaaaaaa"), device(2, "token-bbbbbbbbbbbb")],
      payload: pushPayload(ROW),
      send: async () => {
        throw new Error("credentials revoked");
      },
      prune: (d) => pruned.push(d.id),
    });
    assert.deepEqual(pruned, []);
    assert.equal(result.results.length, 2);
    for (const r of result.results) {
      assert.equal(r.ok, false);
      assert.match(r.error, /credentials revoked/);
    }
  });

  it("says so, rather than claiming a send, when no device is registered", async () => {
    const result = await fanOutFcm({
      devices: [],
      payload: pushPayload(ROW),
      send: async () => assert.fail("nothing to send to"),
      prune: () => assert.fail("nothing to prune"),
    });
    assert.deepEqual(result, {
      configured: true,
      reason: "no device is registered",
      results: [],
    });
  });
});

describe("the grace window's re-check", () => {
  it("sends a row that is still unread when the window elapses", () => {
    assert.equal(stillUnread({ read_at: null }), true);
  });

  it("sends nothing for a row read inside the window", () => {
    // Read at the desk, auto-resolved by the agent re-engaging, or taken over
    // by the Manager — all three set read_at, and all three cancel the buzz.
    assert.equal(stillUnread({ read_at: 1779000042 }), false);
  });

  it("sends nothing for a row that was deleted inside the window", () => {
    assert.equal(stillUnread(undefined), false);
  });
});

describe("an unconfigured host", () => {
  it("reports what it did not do, and never a fake success", () => {
    const result = notDelivered("no Firebase service account at /nowhere.json");
    assert.equal(result.configured, false);
    assert.match(result.reason, /no Firebase service account/);
    assert.deepEqual(result.results, []);
  });
});
