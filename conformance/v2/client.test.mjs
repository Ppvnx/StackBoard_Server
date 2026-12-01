/**
 * The typed v2 client (M1-F0, D1) — `lib/v2/client.mjs`, against the harness
 * host.
 *
 * D1's claim is not "the client can fetch". It is that a response which misses
 * its schema becomes a VISIBLE error instead of an empty render — so the cases
 * that carry the deliverable are the failures: a body that violates the schema
 * it was parsed with must reject, and a `/api/v2` error body must arrive with
 * its code intact so a caller branches on `not_found` rather than re-deriving
 * it from a status.
 *
 * The schemas here are written inline rather than imported from
 * `lib/api_v2/schemas/*`: those are TypeScript, this file is plain ESM run
 * straight by node, and what is under test is the CLIENT — the wire contract
 * itself is M0's own group tests. An inline schema also lets a case declare a
 * deliberately WRONG shape, which is the only way to exercise the parse failure
 * against a real server response.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { z } from "zod";
import { BASE_URL, PORT, startHost, stopHost } from "../helpers/host.mjs";
import { V2Error } from "../../lib/v2/base.mjs";
import { v2Delete, v2Get, v2Patch, v2Post } from "../../lib/v2/client.mjs";

// The client resolves a server-side call to `127.0.0.1:$PORT`. Inside the host
// that is the host's own port; out here it has to be pointed at the harness, or
// every request in this file would hit the user's live board on :8442. Set
// before the first call, never cached by the client — that is why `v2Url` reads
// the env per request.
process.env.PORT = String(PORT);

/** The real shape of GET /api/v2/version (lib/api_v2/schemas/version.ts). */
const versionSchema = z.object({
  behind: z.number().int().nonnegative(),
  upstream: z.string().min(1),
  comparable: z.boolean(),
});

/** Enough of a task to prove a write round-tripped. */
const taskSchema = z.object({ id: z.number().int(), title: z.string(), column_id: z.string() });
const deletedSchema = z.object({ deleted: z.literal(true) });

/** Assert a call rejects with a V2Error, and hand the error back. */
async function rejectsV2(promise, what) {
  try {
    const value = await promise;
    assert.fail(`${what}: expected a V2Error, resolved with ${JSON.stringify(value)}`);
  } catch (err) {
    assert.ok(err instanceof V2Error, `${what}: expected a V2Error, got ${err}`);
    return err;
  }
}

describe("lib/v2 client", () => {
  let host;

  before(async () => {
    host = await startHost();
  });

  after(async () => {
    await stopHost(host);
  });

  describe("reads", () => {
    it("returns a schema-parsed body for GET /api/v2/version", async () => {
      const version = await v2Get("/api/v2/version", versionSchema);
      assert.equal(typeof version.behind, "number");
      assert.equal(typeof version.upstream, "string");
      assert.equal(typeof version.comparable, "boolean");
      // Parsed, not merely passed through: the value is the schema's output.
      assert.deepEqual(Object.keys(version).sort(), ["behind", "comparable", "upstream"]);
    });

    it("throws, carrying zod's issues, when a body violates its schema", async () => {
      // The route really does answer 200 with `behind: <number>` — this schema
      // is the lie, standing in for a server whose payload drifted from the
      // contract, which is exactly what M2's Dart client would hit.
      const err = await rejectsV2(
        v2Get("/api/v2/version", versionSchema.extend({ behind: z.string() })),
        "a schema violation"
      );
      assert.equal(err.code, "invalid_response");
      assert.equal(err.status, 200, "the request itself succeeded — the BODY is wrong");
      assert.ok(Array.isArray(err.details), "the zod issues ride along on `details`");
      const issue = err.details.find((i) => i.path.join(".") === "behind");
      assert.ok(issue, `no issue named the offending field: ${JSON.stringify(err.details)}`);
      assert.match(String(issue.message), /string/i);
      assert.match(err.message, /schema/i);
      assert.equal(err.path, "/api/v2/version");
    });

    it("never resolves to an empty value when the parse fails", async () => {
      // The failure mode D1 exists to prevent: a screen that renders nothing
      // and looks merely idle. An empty array/object here would be the bug.
      let resolved = "no";
      await v2Get("/api/v2/version", z.object({ nope: z.string() })).then(
        (v) => (resolved = v),
        () => {}
      );
      assert.equal(resolved, "no", "a failed parse must not resolve at all");
    });

    it("decodes a /api/v2 error body into V2Error with its code preserved", async () => {
      const missing = await rejectsV2(
        v2Get("/api/v2/tasks/99999999", taskSchema),
        "a task that does not exist"
      );
      assert.equal(missing.code, "not_found", "the server's own code, not a status re-derivation");
      assert.equal(missing.status, 404);
      assert.match(missing.message, /not found/i, "the server's message survives");

      const bad = await rejectsV2(
        v2Get("/api/v2/tasks/not-a-number", taskSchema),
        "a malformed id"
      );
      assert.equal(bad.code, "invalid_request", "a different body means a different code");
      assert.equal(bad.status, 400);
    });

    it("reports a request that never got an answer as `network`", async () => {
      const err = await rejectsV2(
        v2Get("/api/v2/version", versionSchema, { signal: AbortSignal.abort() }),
        "an aborted request"
      );
      assert.equal(err.code, "network");
      assert.equal(err.status, null);
    });
  });

  describe("writes", () => {
    it("round-trips a task through v2Post, v2Patch and v2Delete", async () => {
      const created = await v2Post(
        "/api/v2/tasks",
        { title: "M1-F0 client fixture" },
        taskSchema
      );
      assert.equal(created.title, "M1-F0 client fixture");
      assert.equal(created.column_id, "backlog");

      const moved = await v2Patch(
        `/api/v2/tasks/${created.id}`,
        { title: "M1-F0 client fixture (renamed)" },
        taskSchema
      );
      assert.equal(moved.id, created.id);
      assert.equal(moved.title, "M1-F0 client fixture (renamed)");

      const gone = await v2Delete(`/api/v2/tasks/${created.id}`, deletedSchema);
      assert.deepEqual(gone, { deleted: true });
      await rejectsV2(v2Get(`/api/v2/tasks/${created.id}`, taskSchema), "the deleted task");
    });

    it("surfaces a rejected request body as invalid_request", async () => {
      const err = await rejectsV2(
        v2Post("/api/v2/tasks", { title: "" }, taskSchema),
        "an empty title"
      );
      assert.equal(err.code, "invalid_request");
      assert.equal(err.status, 400);
    });
  });

  // ── the stream the hub rides ────────────────────────────────────────────

  /**
   * `GET /api/v2/events` read with `fetch` + a stream reader — no `EventSource`
   * needed, which is the point: the browser hub (components/events.ts) keys its
   * subscriptions on the SSE event NAME, and this proves the server really does
   * name the frame after the resource. The `ping` handshake is the ordering
   * anchor, so the move cannot fire before the subscription is attached and the
   * test needs no sleep.
   */
  it("delivers a `task` frame when a seeded task is moved between columns", async () => {
    const task = await v2Post("/api/v2/tasks", { title: "M1-F0 stream fixture" }, taskSchema);
    const abort = new AbortController();
    const timer = setTimeout(() => abort.abort(), 30_000);
    try {
      const res = await fetch(`${BASE_URL}/api/v2/events`, {
        signal: abort.signal,
        headers: { accept: "text/event-stream" },
      });
      assert.equal(res.status, 200);
      assert.match(res.headers.get("content-type") ?? "", /text\/event-stream/);

      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";
      let triggered = false;
      for (;;) {
        const { value, done } = await reader.read();
        assert.ok(!done, "the stream closed before the frame arrived");
        buf += decoder.decode(value, { stream: true });
        let i;
        while ((i = buf.indexOf("\n\n")) >= 0) {
          const raw = buf.slice(0, i);
          buf = buf.slice(i + 2);
          const name = /^event: (.+)$/m.exec(raw)?.[1];
          const data = /^data: (.+)$/m.exec(raw)?.[1];
          if (!name || !data) continue; // a `: heartbeat` comment
          if (name === "ping" && !triggered) {
            triggered = true;
            // Moved through the client under test, so the write path and the
            // stream are asserted in one motion.
            await v2Patch(`/api/v2/tasks/${task.id}`, { column_id: "in_progress" }, taskSchema);
            continue;
          }
          if (name !== "task") continue;
          const frame = JSON.parse(data);
          if (frame.id !== task.id) continue;
          // The SSE event name IS the resource — what the hub subscribes on.
          assert.equal(frame.resource, "task");
          assert.equal(name, frame.resource);
          assert.equal(frame.project_id, null, "an ordinary task belongs to no project");
          assert.equal(frame.event, "task.column_changed");
          assert.equal(frame.data.column, "in_progress");
          return;
        }
      }
    } finally {
      clearTimeout(timer);
      abort.abort();
      await v2Delete(`/api/v2/tasks/${task.id}`).catch(() => {});
    }
  });
});
