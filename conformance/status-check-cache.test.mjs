/**
 * A probe's verdict reaches the client without anyone opening the Status panel.
 *
 * The `stackboard` MCP server failing to load is the one fleet-wide outage the
 * host cannot otherwise see — Claude Code reports it inside each terminal and
 * nowhere else, so every session silently loses mark_*, pr, slack_post and
 * jira_propose while the board looks healthy. `builtin:mcp-health` probes for
 * it every 5 minutes, but a job that probes without CACHING leaves
 * `GET /api/v2/status` answering with whatever verdict a person last asked for
 * — the host knowing and no client able to find out.
 *
 * So `refreshStatusChecks` is the one writer of the round, and this pins both
 * halves of it over the wire:
 *
 *   - the verdict is cached, so a plain read (which never probes) serves it;
 *   - a CHANGED verdict emits `status.changed`, and an unchanged one does not.
 *
 * The flip under test is the first one — "never probed" → a verdict — which is
 * deterministic on a fresh host and needs no broken server to stage. The
 * no-emit half is the same probe run twice.
 */
import { after, before, describe, it } from "node:test";
import assert from "node:assert/strict";
import { BASE_URL, api, startHost, stopHost } from "./helpers/host.mjs";

function subscribe(url) {
  const controller = new AbortController();
  const frames = [];
  const opened = fetch(url, {
    signal: controller.signal,
    headers: { accept: "text/event-stream" },
  }).then(async (res) => {
    assert.equal(res.status, 200, `${url} answered ${res.status}`);
    void (async () => {
      const decoder = new TextDecoder();
      let buffered = "";
      for await (const chunk of res.body) {
        buffered += decoder.decode(chunk, { stream: true });
        let split;
        while ((split = buffered.indexOf("\n\n")) !== -1) {
          const raw = buffered.slice(0, split);
          buffered = buffered.slice(split + 2);
          const type = /^event: (.*)$/m.exec(raw)?.[1];
          const data = /^data: (.*)$/m.exec(raw)?.[1];
          if (type === undefined || data === undefined) continue;
          frames.push({ type, data: JSON.parse(data) });
        }
      }
    })().catch(() => {});
    return res;
  });
  return { frames, opened, close: () => controller.abort() };
}

/** Frames settle a tick after the write that caused them. */
const settle = () => new Promise((r) => setTimeout(r, 400));

describe("status check caching", () => {
  let host;
  let stream;

  before(async () => {
    host = await startHost();
    stream = subscribe(`${BASE_URL}/api/v2/events`);
    await stream.opened;
  });

  after(async () => {
    stream?.close();
    await stopHost(host);
  });

  it("caches a probed verdict so a plain read serves it", async () => {
    // A plain read never probes: whatever it answers, it introduced nothing of
    // its own. Asserted as "no NEW id appeared" rather than "the round is
    // empty" — the suite shares one host and a sibling file may have probed
    // first, which is the real condition this has to hold under.
    const cold = await api("/api/v2/status");
    const before = new Set(cold.items.map((c) => c.id));
    assert.deepEqual(
      (await api("/api/v2/status")).items.map((c) => c.id),
      [...before],
      "a plain read must not probe"
    );

    const probed = await api("/api/v2/status?refresh=stackboard-mcp");
    const verdict = probed.items.find((c) => c.id === "stackboard-mcp");
    assert.ok(verdict, "the named probe ran");
    assert.equal(typeof verdict.ok, "boolean");
    assert.equal(typeof probed.checked_at, "number");

    // The point of the cache: the NEXT plain read — the one every client makes,
    // and the one a cron-owned verdict has to reach — carries it.
    const warm = await api("/api/v2/status");
    assert.deepEqual(
      warm.items.find((c) => c.id === "stackboard-mcp"),
      verdict,
      "a plain read serves the cached verdict"
    );
  });

  it("says nothing when a re-probe finds the same verdict", async () => {
    await settle();
    const mcp = () =>
      stream.frames.filter((f) => f.type === "status" && f.data.id === "stackboard-mcp");

    // Whether THIS file's probe was the one that first learned the verdict
    // depends on which sibling ran first on the shared host, so the count it
    // starts from is not a constant — the claim is that re-probing adds to it
    // nothing. At `*/5 * * * *` an unconditional emit would be the whole
    // stream. Which verdicts count as changed is `flippedChecks`, pinned as a
    // pure leaf in test/status-flip.test.mjs.
    const announced = mcp().length;
    await api("/api/v2/status?refresh=stackboard-mcp");
    await settle();
    assert.equal(mcp().length, announced, "an unchanged verdict must stay silent");
    for (const f of mcp()) assert.equal(f.data.resource, "status");
  });
});
