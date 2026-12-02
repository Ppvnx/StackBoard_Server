/**
 * The people group: who you work with, derived from what the board already has.
 *
 * What is worth pinning here is the DERIVATION, because every input is a table
 * somebody else writes and nothing fails loudly when one stops arriving:
 *
 *   - a colleague's work comes out of the Jira mirror's `task.jira_assignee_*`,
 *     rolled up to EPICS and never listed as tickets;
 *   - a finished or stale ticket is not load (that distinction is the whole
 *     reason `load.active` is believable);
 *   - one person under a Jira name AND a GitHub login is ONE card — the merge
 *     is the piece whose failure attributes one colleague's work to another;
 *   - what somebody is WORKING ON is written by a model, from local rows only,
 *     and nothing it says reaches the page without citing a row it was handed.
 *     The model here is a local stand-in that cites everything plus one
 *     reference it invented.
 *
 * Seeded straight into the harness's SQLite, because no `/api/v2` route sets an
 * assignee: the Jira sync is the only writer and it needs a live Jira. Rows are
 * inert data (no agent_run, no column move), so nothing here can wake the host's
 * schedulers — see test/helpers/host.mjs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";

const DAY = 86_400;
const now = () => Math.floor(Date.now() / 1000);

let host;

before(async () => {
  host = await startHost();
  const db = new Database(DB_PATH);
  const task = db.prepare(
    `INSERT INTO task (title, description, column_id, jira_key, jira_assignee_account_id,
                       jira_assignee_name, jira_assignee_email, jira_issue_type,
                       jira_parent_key, updated_at)
     VALUES (?, '', ?, ?, ?, ?, ?, ?, ?, ?)`
  );
  // The epic two of Dana's tickets hang off — its TITLE is what a card shows.
  task.run("Checkout rewrite", "backlog", "PEO-100", null, null, null, "Epic", null, now());
  const dana = ["acct-dana", "Dana Hughes", "dana.hughes@example.com"];
  task.run("ship the cart", "in_progress", "PEO-1", ...dana, "Task", "PEO-100", now());
  task.run("ship the till", "backlog", "PEO-2", ...dana, "Task", "PEO-100", now() - DAY);
  task.run("one-off", "backlog", "PEO-3", ...dana, "Bug", null, now() - 2 * DAY);
  // Not load: one finished, one nobody has touched in three months.
  task.run("shipped already", "done", "PEO-4", ...dana, "Task", null, now());
  task.run("forgotten", "backlog", "PEO-5", ...dana, "Task", null, now() - 90 * DAY);
  // A second person, with an open PR — and the GitHub login that must merge
  // onto this same Jira identity rather than becoming a second card.
  task.run("their thing", "backlog", "PEO-6", "acct-kim", "Kim Alvarez", "kim@example.com", "Task", null, now());
  // An epic ASSIGNED to someone is a container, not a thing they are doing —
  // counting it would put every epic owner permanently at the top of the load
  // ranking and list the epic twice on their own card.
  task.run("Dana's epic", "backlog", "PEO-200", ...dana, "Epic", null, now());
  const pr = db.prepare(
    `INSERT INTO pr_snapshot (url, state, author, reviews_json, comments_json, checked_at)
     VALUES (?, ?, ?, ?, '[]', ?)`
  );
  pr.run("https://github.com/acme/app/pull/7", "OPEN", "kimalvarez", "[]", now());
  // The three shapes a machine account arrives in. Only the first is labelled
  // by GitHub; the other two are ordinary Users with more PRs than any human,
  // and corroboration is the only thing that tells them apart.
  pr.run(
    "https://github.com/acme/app/pull/8",
    "MERGED",
    "terrateam-runner",
    JSON.stringify([
      { author: { login: "github-actions", __typename: "Bot" } },
      { author: { login: "dependabot[bot]", __typename: "User" } },
    ]),
    now()
  );
  // Slack: Dana is first seen as a bare id (a thread stores `author_name` only
  // for its trigger author), and named only in a later row's messages. Jira
  // calls her by a different name entirely — the shape that put colleagues'
  // legal names on the page.
  const conv = db.prepare(
    `INSERT INTO slack_activity (dedup_key, kind, channel, author, author_name, text, ts, messages, created_at)
     VALUES (?, 'dm', 'D1', ?, ?, '', '1', ?, ?)`
  );
  conv.run("peo-a", "UDANA", null, "[]", now());
  conv.run(
    "peo-b",
    "UDANA",
    null,
    JSON.stringify([{ author: "UDANA", authorName: "Dana Hughes", authorAvatar: "a.png", text: "hi", ts: "2" }]),
    now()
  );

  // ── what a summary is written from ────────────────────────────────────
  // Dana is in the active sprint, so she is read on her own; Kim is not.
  db.prepare(`UPDATE task SET jira_in_sprint = 1 WHERE jira_key IN ('PEO-1', 'PEO-2')`).run();
  // A message of hers from TODAY (the rows above carry epoch-second `ts`s, far
  // outside any window), in a thread somebody else opened.
  db.prepare(
    `INSERT INTO slack_activity (dedup_key, kind, channel, channel_name, author, author_name,
                                 text, permalink, ts, messages, created_at)
     VALUES ('peo-today', 'channel', 'C_PEO', 'checkout', 'UOTHER', 'Someone Else',
             'is the till landing this week?', 'https://example.slack.com/archives/C_PEO/p5', ?, ?, ?)`
  ).run(
    String(now() - 60),
    JSON.stringify([
      { author: "UOTHER", authorName: "Someone Else", authorAvatar: null, text: "is the till landing this week?", ts: String(now() - 60) },
      { author: "UDANA", authorName: "Dana Hughes", authorAvatar: null, text: "yes, the cart is blocked on it", ts: String(now() - 30) },
    ]),
    now()
  );
  db.prepare(`UPDATE pr_snapshot SET title = 'ship the till' WHERE url LIKE '%/pull/7'`).run();
  // A call she spoke in. The Meet copilot's transcripts are plain files under
  // STACKBOARD_MEET_DIR, dated by their stem — today's, so it never ages out.
  const meetDir = path.join(path.dirname(DB_PATH), "meet");
  fs.mkdirSync(meetDir, { recursive: true });
  fs.writeFileSync(
    path.join(meetDir, `checkout-${new Date().toISOString().slice(0, 10)}T09-00-00.md`),
    "# Meet Checkout sync (checkout) — today\n\n" +
      "**Dana Hughes**: the cart is blocked until the till lands\n" +
      "**Dana Hughes**: okay\n" +
      "**You**: noted, thanks for the update on that\n"
  );

  db.close();
});

after(() => stopHost(host));

describe("GET /api/v2/people", () => {
  it("rolls a person's active tickets up to the epics they sit under", async () => {
    const { people } = await api("/api/v2/people?refresh=1");
    const dana = people.find((p) => p.name === "Dana Hughes");
    assert.ok(dana, "the Jira mirror alone is enough to put someone on this page");
    assert.deepEqual(
      dana.working_on.map((w) => [w.title, w.count, w.is_epic]),
      [
        ["Checkout rewrite", 2, true],
        ["one-off", 1, false],
      ],
      "two tickets under one epic are one line carrying its TITLE; an orphan is its own"
    );
    assert.equal(dana.email, "dana.hughes@example.com");
    assert.equal(
      dana.working_on.some((w) => w.title === "Dana's epic"),
      false,
      "an epic they OWN is a container, not a line of their work"
    );
  });

  it("counts only live tickets as load — done and stale are not a plate", async () => {
    const { people } = await api("/api/v2/people");
    const dana = people.find((p) => p.name === "Dana Hughes");
    assert.equal(dana.load.active, 3, "done, stale and the epic they own are not load");
    assert.equal(dana.load.label, "steady");
    assert.equal(dana.load.open_prs, 0);
  });

  it("merges a Jira name and the GitHub login that squashes it into one card", async () => {
    const { people } = await api("/api/v2/people");
    const kims = people.filter((p) => /kim/i.test(p.name) || p.github_login === "kimalvarez");
    assert.equal(kims.length, 1, "`Kim Alvarez` and `kimalvarez` are one person, not two cards");
    assert.equal(kims[0].github_login, "kimalvarez");
    assert.equal(kims[0].jira_account_id, "acct-kim");
    assert.equal(kims[0].load.open_prs, 1, "their open PR rides along in the numbers");
  });

  it("keeps machine accounts off a page about colleagues", async () => {
    const { people } = await api("/api/v2/people");
    const names = people.map((p) => p.github_login);
    assert.equal(names.includes("github-actions"), false, "GitHub labels this one a Bot");
    assert.equal(names.includes("dependabot[bot]"), false, "and this one labels itself");
    assert.equal(
      names.includes("terrateam-runner"),
      false,
      "an ordinary User seen ONLY in pull requests is a service account, not a colleague"
    );
    assert.equal(names.includes("kimalvarez"), true, "corroborated by a Jira identity — kept");
  });

  it("calls someone by the name you know them by, not the one Jira has", async () => {
    const { people } = await api("/api/v2/people");
    const dana = people.find((p) => p.slack_id === "UDANA");
    assert.ok(dana, "the Slack identity merged onto a person");
    assert.equal(dana.name, "Dana Hughes", "named by a later row, not left as `UDANA`");
    assert.equal(dana.avatar, "a.png", "and the portrait rides along");
    assert.equal(
      people.some((p) => /^U[A-Z]+$/.test(p.name)),
      false,
      "no raw Slack id is ever shown as a name"
    );
  });

  it("says which sources answered, so an empty view is explicable", async () => {
    const view = await api("/api/v2/people");
    assert.equal(view.sources.jira, true, "the board's Jira mirror has rows");
    assert.equal(view.sources.slack, true, "the seeded conversation counts");
    assert.equal(view.sources.github, true, "the PR snapshot counts");
    // Nobody is on the `team`: that needs Slack user groups, and the harness has
    // no token to read them with. That is the point of `sources` — a thin view
    // is legible rather than silently wrong.
    assert.equal(view.people.every((p) => !p.team), true);
  });

  it("orders by closeness and never ranks the user among their own colleagues", async () => {
    const { me, people } = await api("/api/v2/people");
    assert.equal(people.some((p) => p.is_me), false, "`me` is served apart from the list");
    if (me) assert.equal(me.close, false, "the user is never their own close colleague");
    const scores = people.map((p) => p.closeness);
    assert.deepEqual(scores, [...scores].sort((a, b) => b - a), "closest first");
  });
});

describe("what each person is working on", () => {
  const json = (method, payload) => ({ method, body: JSON.stringify(payload) });
  let model;
  const STAND_IN = "people-test-model";

  /** A model that cites everything it was handed — and one reference it made
   *  up. One line per person, which is the shape the agent is asked for. */
  before(async () => {
    const calls = [];
    const server = http.createServer((req, res) => {
      let body = "";
      req.on("data", (chunk) => (body += chunk));
      req.on("end", () => {
        const prompt = JSON.parse(body).messages[0].content;
        calls.push(prompt);
        const lines = prompt
          .split(/^## /m)
          .slice(1)
          .map((block) =>
            JSON.stringify({
              p: block.split(" ")[0],
              headline: `on the checkout (${block.split(" ")[0]})`,
              items: [
                {
                  title: "Checkout",
                  summary: "Shipping it.",
                  refs: [...[...block.matchAll(/^\[([A-Z]\d+)\]/gm)].map((m) => m[1]), "Z9"],
                },
              ],
            })
          );
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ content: [{ type: "text", text: lines.join("\n") }] }));
      });
    });
    await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
    model = { server, calls };
  });

  /**
   * Point the `people_summary` agent at the stand-in, through a provider and a
   * launcher that are this file's ALONE. Borrowing the shared `anthropic-api`
   * provider is what this used to do, and in a whole-suite run the preset test
   * repoints that provider mid-pass — every call then went to the preset's
   * gateway instead of here. Called before EVERY pass, not once: files share
   * one host, and a sibling restoring `providers` or `launchers` from its own
   * snapshot takes these two with it.
   */
  async function standIn() {
    const s = await api("/api/v2/settings");
    if (!s.providers.some((p) => p.id === STAND_IN)) {
      const env = { ANTHROPIC_BASE_URL: `http://127.0.0.1:${model.server.address().port}`, ANTHROPIC_API_KEY: "test" };
      await api(
        "/api/v2/settings",
        json("PATCH", { providers: [...s.providers, { id: STAND_IN, label: "People test", type: "anthropic-api", env }] })
      );
    }
    if (!s.launchers.some((l) => l.name === STAND_IN)) {
      await api("/api/v2/launchers", json("POST", { name: STAND_IN, provider: STAND_IN, model: "stand-in" }));
    }
    await api("/api/v2/agents/people_summary", json("PATCH", { launcher_name: STAND_IN }));
  }

  after(async () => {
    await api("/api/v2/agents/people_summary", json("PATCH", { launcher_name: "" }));
    await api(`/api/v2/launchers/${STAND_IN}`, { method: "DELETE" }).catch(() => {});
    const { providers } = await api("/api/v2/settings");
    await api(
      "/api/v2/settings",
      json("PATCH", { providers: providers.filter((p) => p.id !== STAND_IN), people: { individual: [], grouped: [] } })
    );
    model.server.close();
  });

  /**
   * The view once a pass has LANDED. A pass whose call failed keeps what it had
   * and asks again next time (that is the product's own rule), so a pass a
   * sibling file knocked the stand-in out from under is simply run again.
   */
  async function summarised(landed = () => true) {
    for (let attempt = 0; attempt < 5; attempt++) {
      await standIn();
      assert.equal((await api("/api/v2/people?refresh=1")).summarizing, true, "a refresh starts a pass and says so");
      let view;
      for (let i = 0; i < 240; i++) {
        view = await api("/api/v2/people");
        if (!view.summarizing) break;
        await new Promise((r) => setTimeout(r, 250));
      }
      if (view.summarizing) throw new Error("the summary pass never finished");
      if (landed(view)) return view;
    }
    throw new Error("no pass reached the stand-in model");
  }
  const about = (name) => model.calls.filter((c) => c.includes(`— ${name}`));
  const kinds = (person) => [...new Set(person.summary.items.flatMap((i) => i.evidence.map((e) => e.kind)))].sort();

  it("reads the sprint one person at a time and everybody else in one call", async () => {
    const find = (view) => [
      view.people.find((p) => p.name === "Dana Hughes"),
      view.people.find((p) => p.github_login === "kimalvarez"),
    ];
    const [dana, kim] = find(await summarised((view) => find(view).every((p) => p?.summary)));
    assert.equal(dana.in_sprint, true);
    assert.equal(dana.tier, "individual", "a ticket in the active sprint is the default list");
    assert.equal(kim.tier, "group");

    const hers = about("Dana Hughes");
    assert.equal(hers.length, 1);
    assert.equal(hers[0].match(/^## /gm).length, 1, "a call about her alone");
    const shared = about("Kim Alvarez");
    assert.equal(shared.length, 1, "everybody else shares ONE call");
    assert.equal(shared[0].includes("Dana Hughes —"), false);

    assert.deepEqual(kinds(dana), ["meeting", "slack", "ticket"], "all three local sources that hold her");
    assert.deepEqual([...dana.summary.sources].sort(), kinds(dana));
    const evidence = dana.summary.items[0].evidence;
    assert.deepEqual(
      evidence.filter((e) => e.kind === "ticket").map((e) => e.where).sort(),
      ["PEO-1", "PEO-2"],
      "her sprint — not the finished ticket, the stale one, or the epic she owns"
    );
    assert.match(
      evidence.find((e) => e.kind === "slack").text,
      /^\(in a thread about: is the till landing this week\?\) yes, the cart is blocked on it$/,
      "her words, led by what the thread she answered was about"
    );
    assert.equal(
      evidence.find((e) => e.kind === "meeting").text,
      "the cart is blocked until the till lands",
      "what she said in the call — a one-word caption is not work"
    );
    assert.equal(
      dana.summary.items[0].evidence.length,
      hers[0].match(/^\[[A-Z]\d+\]/gm).length,
      "every record she was read from is cited; the reference the model invented is not"
    );
    assert.deepEqual(kinds(kim), ["pr"], "Kim's ticket is unstarted backlog — the PR is what they are on");
    assert.equal(kim.summary.items[0].evidence[0].text, "Opened: ship the till (open)");
  });

  it("asks again only about what changed", async () => {
    // HER calls, not all of them: the shared call's input is everyone else on
    // the host, and sibling files seed people into it while this runs.
    const before = about("Dana Hughes").length;
    await summarised();
    assert.equal(about("Dana Hughes").length, before, "nothing of hers moved, so nothing was asked");

    const db = new Database(DB_PATH);
    db.prepare(
      `INSERT INTO slack_activity (dedup_key, kind, channel, author, author_name, text, ts, messages, created_at)
       VALUES ('peo-later', 'dm', 'D1', 'UDANA', 'Dana Hughes', 'the till landed, cart is unblocked', ?, '[]', ?)`
    ).run(String(now()), now());
    db.close();
    const { people } = await summarised(() => about("Dana Hughes").length > before);
    assert.equal(about("Dana Hughes").length, before + 1, "one new message of Dana's is one call about Dana");
    assert.match(about("Dana Hughes").at(-1), /the till landed, cart is unblocked/);
    assert.ok(people.find((p) => p.name === "Dana Hughes").summary);
  });

  it("lets the user move someone between the two runs", async () => {
    const dana = "dana.hughes@example.com";
    await api("/api/v2/settings", json("PATCH", { people: { individual: ["kim@example.com"], grouped: [dana] } }));
    const { people } = await api("/api/v2/people");
    assert.equal(people.find((p) => p.id === dana).tier, "group", "a sprint-mate taken off the list");
    assert.equal(people.find((p) => p.id === "kim@example.com").tier, "individual", "and someone added to it");
  });
});
