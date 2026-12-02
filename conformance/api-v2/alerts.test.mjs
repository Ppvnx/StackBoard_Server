/**
 * The v2 alerts group — Monitoring › Alerts, with the bundled Grafana source
 * read from a FAKE Grafana on a local port that sits behind a fake sign-in
 * gate (a cookie, else a 302 to a login page — what a Google SSO proxy or
 * Cloudflare Access does), so the Alertmanager request (path, filters, token,
 * the gate's cookie) and the mapping to the wire shape are both proven over the
 * wire. An installed extension's `host.alerts` source is proven in
 * extensions.test.mjs on its fixture. The Sign in itself needs a human in a
 * Chrome window; what is asserted of it is that a bad URL is refused before
 * any window opens.
 *
 * Grafana is `default_enabled: false` with a setup step, so each test that
 * needs it stamps the step, switches it on and restores it off. Solo: that
 * switch, and the action items and notifications `builtin:alerts-watch` files,
 * are host-wide.
 */
import assert from "node:assert/strict";
import http from "node:http";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "../helpers/host.mjs";

let host;
let grafana;
let grafanaUrl;
/** The last request the fake saw. */
let seen = null;
const GATE = "gate_sso=signed";
// Unique per run: the harness's DB outlives a run, and an alert's action item
// is filed once per firing episode (source, id, startsAt) — forever.
const STARTED = new Date(Math.floor(Date.now() / 1000) * 1000).toISOString();
const FINGERPRINT = `f${Date.now()}`;
const BRIEF =
  "[critical] HighCPU — CPU over 90% for 5m\n" +
  `Source: Grafana · firing since ${STARTED}\n` +
  "Labels: instance=api-1\n" +
  "runbook_url: https://runbooks.invalid/cpu\n" +
  "Link: https://grafana.invalid/alerting/grafana/u1/view";

const FIRING = [
  {
    fingerprint: FINGERPRINT,
    labels: { alertname: "HighCPU", severity: "critical", instance: "api-1", __alert_rule_uid__: "u1" },
    annotations: { summary: "CPU over 90% for 5m", runbook_url: "https://runbooks.invalid/cpu", __orgId__: "1" },
    startsAt: STARTED,
    generatorURL: "https://grafana.invalid/alerting/grafana/u1/view",
    status: { state: "active", silencedBy: [], inhibitedBy: [] },
  },
  { labels: { alertname: "no fingerprint" } },
  { fingerprint: "hb", labels: { alertname: "Watchdog", heartbeat: "true" }, startsAt: STARTED },
];
/** What the fake answers — emptied to make the alert stop firing. */
let served = FIRING;

before(async () => {
  host = await startHost({ solo: true });
  grafana = http.createServer((req, res) => {
    seen = { url: req.url, auth: req.headers.authorization, cookie: req.headers.cookie };
    if (req.headers.cookie !== GATE) {
      res.writeHead(302, { location: "https://sso.invalid/start" }).end();
      return;
    }
    if (req.headers.authorization !== "Bearer glsa_good") {
      res.writeHead(401).end('{"message":"invalid API key"}');
      return;
    }
    res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(served));
  });
  await new Promise((r) => grafana.listen(0, "127.0.0.1", r));
  grafanaUrl = `http://127.0.0.1:${grafana.address().port}/`;
});
after(async () => {
  await new Promise((r) => grafana.close(r));
  await stopHost(host);
});

const patch = (body) => api("/api/v2/extensions/grafana", { method: "PATCH", body: JSON.stringify(body) });

/** Run [fn] with Grafana on and signed in as [token] + [cookie], then switch it back off. */
async function withGrafana({ token = "glsa_good", cookie = GATE } = {}, fn) {
  await api("/api/v2/extensions/grafana/setup", { method: "POST" });
  await patch({ enabled: true, config: { url: grafanaUrl, token, cookie, ignore: "heartbeat=true" } });
  try {
    await fn();
  } finally {
    await patch({ enabled: false, config: { url: null, token: null, cookie: null, ignore: null } });
  }
}

describe("GET /api/v2/alerts", { concurrency: 1 }, () => {
  it("lists no Grafana source while the extension is off", async () => {
    const { sources } = await api("/api/v2/alerts");
    assert.ok(!sources.some((s) => s.id === "grafana"));
  });

  it("reads Grafana's firing alerts with the token and the gate's cookie, and maps them", async () => {
    await withGrafana({}, async () => {
      const { items, sources } = await api("/api/v2/alerts");
      assert.deepEqual(sources.find((s) => s.id === "grafana"), { id: "grafana", name: "Grafana", error: null });
      assert.equal(
        seen.url,
        "/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false",
        "active only, silenced and inhibited left out; the trailing slash on the URL is trimmed"
      );
      assert.equal(seen.auth, "Bearer glsa_good");
      assert.equal(seen.cookie, GATE, "the sign-in window's session gets it past the gate");
      assert.deepEqual(
        items.filter((a) => a.source === "grafana"),
        [
          {
            source: "grafana",
            id: FINGERPRINT,
            title: "HighCPU",
            severity: "critical",
            summary: "CPU over 90% for 5m",
            labels: { alertname: "HighCPU", severity: "critical", instance: "api-1" },
            annotations: { summary: "CPU over 90% for 5m", runbook_url: "https://runbooks.invalid/cpu" },
            started_at: Date.parse(STARTED),
            url: "https://grafana.invalid/alerting/grafana/u1/view",
            brief: BRIEF,
          },
        ],
        "Grafana's own __ keys dropped; no fingerprint, or an ignored label (the heartbeat), skipped"
      );
    });
  });

  it("a lapsed gate session reads as 'sign in again' — one notification whose button signs in, cleared by the next good read", async () => {
    const lapsed = async () =>
      (await api("/api/v2/notifications")).items.filter((n) => n.read_at === null && n.title.startsWith("Grafana's sign-in has lapsed"));
    await withGrafana({ cookie: "gate_sso=expired" }, async () => {
      const { items, sources } = await api("/api/v2/alerts");
      assert.match(sources.find((s) => s.id === "grafana").error, /sign-in page — press Sign in on the Grafana card again/);
      assert.ok(!items.some((a) => a.source === "grafana"));
      await api("/api/v2/alerts");
      assert.equal((await lapsed()).length, 1, "one row, however many reads fail");
      const item = (await api("/api/v2/action-items")).items.find(
        (i) => i.status === "pending" && i.title === "Sign in to Grafana again"
      );
      assert.equal(item?.source_link, "/api/v2/grafana/connect", "its button runs Sign in");
    });
    await withGrafana({}, async () => {
      await api("/api/v2/alerts");
      assert.equal((await lapsed()).length, 0, "a good read clears it");
    });
  });

  it("a rejected token is the source's error, not a failed response", async () => {
    await withGrafana({ token: "glsa_bad" }, async () => {
      const { sources } = await api("/api/v2/alerts");
      assert.match(sources.find((s) => s.id === "grafana").error, /answered 401 — press Sign in/);
    });
  });

  it("History: an episode ends on the first GOOD read it is gone from, never on a failed one, and re-opens if listed again", async () => {
    const mine = (history) => history.filter((e) => e.alert.source === "grafana" && e.alert.id === FINGERPRINT);
    await withGrafana({}, async () => {
      assert.equal(mine((await api("/api/v2/alerts")).history).length, 0, "firing is not history");
    });
    await withGrafana({ token: "glsa_bad" }, async () => {
      assert.equal(mine((await api("/api/v2/alerts")).history).length, 0, "a failed read ends nothing");
    });
    served = [];
    try {
      await withGrafana({}, async () => {
        const before = Date.now();
        const { items, history } = await api("/api/v2/alerts");
        assert.ok(!items.some((a) => a.id === FINGERPRINT));
        const [ended] = mine(history);
        assert.ok(ended && ended.ended_at >= before, "ended by this read");
        assert.equal(ended.alert.brief, BRIEF, "the alert as last seen firing");
        assert.equal(ended.alert.started_at, Date.parse(STARTED));
      });
    } finally {
      served = FIRING;
    }
    await withGrafana({}, async () => {
      assert.equal(mine((await api("/api/v2/alerts")).history).length, 0, "listed again = firing again");
    });
  });

  it("alerts-watch files ONE Start-task item and ONE notification per firing episode", async () => {
    await withGrafana({}, async () => {
      const job = (await api("/api/v2/cron-jobs")).items.find((j) => j.key === "builtin:alerts-watch");
      assert.ok(job, "the job is seeded");
      const ref = `grafana:alert:${FINGERPRINT}:${Date.parse(STARTED)}`;
      // Twice: a still-firing alert is not news on the second pass.
      await runJob(job.id);
      await runJob(job.id);
      const items = (await api("/api/v2/action-items")).items.filter((i) => i.source_ref === ref);
      assert.equal(items.length, 1, "one item for the episode");
      const [item] = items;
      assert.equal(item.kind, "task", "Accept = Start task, with the brief");
      assert.equal(item.source, "extension", "gated by the grafana switch");
      assert.equal(item.title, "Investigate: HighCPU");
      assert.equal(item.detail, `Please investigate the following alert:\n\n${BRIEF}`);
      assert.equal(item.source_link, "https://grafana.invalid/alerting/grafana/u1/view");
      const title = "Alert firing: HighCPU — CPU over 90% for 5m";
      const notes = (await api("/api/v2/notifications")).items.filter((n) => n.title === title);
      assert.equal(notes.length, 1, "one notification for the episode");
      await api(`/api/v2/action-items/${item.id}/dismiss`, { method: "POST" });
    });
  });

  it("the probe says how many are firing", async () => {
    await withGrafana({}, async () => {
      const { items } = await api("/api/v2/status?refresh=grafana");
      const probe = items.find((c) => c.id === "grafana");
      assert.equal(probe.ok, true);
      assert.match(probe.detail, /1 firing$/);
    });
  });
});

describe("POST /api/v2/grafana/connect", { concurrency: 1 }, () => {
  it("refuses a URL that is not http(s) before any window opens", async () => {
    await withGrafana({}, async () => {
      const res = await fetch(`${BASE_URL}/api/v2/grafana/connect`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ url: "file:///etc/passwd" }),
      });
      assert.equal(res.status, 400);
    });
  });

  it("is withdrawn while the extension is off", async () => {
    const res = await fetch(`${BASE_URL}/api/v2/grafana/connect`, { method: "POST", body: "{}" });
    assert.equal(res.status, 404);
  });
});

/** Run a cron job on demand and wait for that run to finish. */
async function runJob(id) {
  // By run id, not a count: the history is capped at `cron.keep_runs`.
  const runs = async () => (await api("/api/v2/cron-jobs")).items.find((j) => j.id === id).runs;
  const last = Math.max(0, ...(await runs()).map((r) => r.id));
  await api(`/api/v2/cron-jobs/${id}/run`, { method: "POST" });
  const deadline = Date.now() + 20_000;
  while (Date.now() < deadline) {
    const run = (await runs()).find((r) => r.id > last && r.status !== "running");
    if (run) {
      assert.equal(run.status, "success", run.log ?? "");
      return;
    }
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`cron job ${id} did not finish`);
}
