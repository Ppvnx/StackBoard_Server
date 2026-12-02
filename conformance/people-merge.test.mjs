// The People view's identity merge and its two scores.
//
// Worth a test because both failure modes are silent: a merge that is too loose
// fuses two colleagues into one card (and attributes one's work to the other),
// and one that is too tight shows the same person three times under three
// names. Neither throws, and neither is obvious on a page you are reading for
// the first time.
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  CLOSE_SCORE,
  NAME_RANK,
  loadLabel,
  mergeIdentities,
  normaliseName,
  rollUpWork,
  scoreCloseness,
} from "../lib/people_merge.mjs";

test("normaliseName agrees across the spellings three systems use", () => {
  assert.equal(normaliseName("Jane Doe"), "janedoe");
  assert.equal(normaliseName("jane.doe@acme.example"), "janedoe");
  assert.equal(normaliseName("janedoe-acme", ["-acme"]), "janedoe");
  assert.equal(normaliseName("Jane-Doe"), "janedoe");
  assert.equal(normaliseName(null), "");
  // The suffix strip must not eat a name that IS the suffix.
  assert.equal(normaliseName("acme", ["-acme"]), "acme");
});

test("one person under four names merges into one record", () => {
  const merged = mergeIdentities(
    [
      { name: "Janet Doe", email: "jane.doe@acme.example", jira_account_id: "j1", channels: { jira: 2 } },
      { name: "Jane Doe", email: "jane.doe@acme.example", slack_id: "U1", avatar: "a.png", channels: { slack: 9 } },
      { name: "janedoe-acme", github_login: "janedoe-acme", channels: { github: 4 } },
    ],
    ["-acme"]
  );
  assert.equal(merged.length, 1, "email joins Jira↔Slack, the name joins GitHub");
  const p = merged[0];
  assert.equal(p.name, "Janet Doe", "the first sighting names them");
  assert.equal(p.avatar, "a.png", "a later sighting fills what the first lacked");
  assert.equal(p.slack_id, "U1");
  assert.equal(p.github_login, "janedoe-acme");
  assert.deepEqual(p.channels, { jira: 2, slack: 9, github: 4 }, "counts add up");
});

test("the label is the name you call them, not the one HR has", () => {
  // These merges are CORRECT — one person, joined on their email — and on this
  // workspace Jira is the system holding the legal name: it says `Eleanor Quill`
  // and `Edwin Marsh` where Slack, the calls and everyone else say Nora and
  // Ted. A directory that calls your colleague by a name you have never
  // used is worse than no directory.
  const [p] = mergeIdentities([
    { name: "Eleanor Quill", email: "nora.quill@x.com", name_rank: NAME_RANK.jira, channels: { jira: 4 } },
    { name: "Nora Quill", slack_id: "U4", name_rank: NAME_RANK.slack, channels: { slack: 18 } },
  ]);
  assert.equal(p.name, "Nora Quill");
  assert.equal(p.jira_account_id ?? null, null);
  assert.deepEqual(p.channels, { jira: 4, slack: 18 }, "all of their work is still on the one card");

  // Rank only breaks a tie between two real names — a Slack HANDLE still loses
  // to the full name Jira has.
  assert.equal(
    mergeIdentities([
      { name: "alex.brook", slack_id: "U7", name_rank: NAME_RANK.slack },
      { name: "Alexandra Brook", email: "alex.brook@x.com", name_rank: NAME_RANK.jira },
    ])[0].name,
    "Alexandra Brook"
  );
});

test("a full name beats a handle, whichever source arrived first", () => {
  // The sources are ordered by AUTHORITY, not by how well they name someone, so
  // the record that wins the merge routinely holds `ted.marsh` while a later one
  // holds "Ted Marsh". A page of handles is not a directory.
  const [p] = mergeIdentities([
    { name: "ted.marsh", slack_id: "U9", channels: { slack: 3 } },
    { name: "Ted Marsh", channels: { meetings: 7 } },
  ]);
  assert.equal(p.name, "Ted Marsh");
  assert.deepEqual(p.channels, { slack: 3, meetings: 7 });
  // And a handle never displaces a name already in hand.
  assert.equal(
    mergeIdentities([
      { name: "Ted Marsh", slack_id: "U9" },
      { name: "ted.marsh", slack_id: "U9" },
    ])[0].name,
    "Ted Marsh"
  );
});

test("two people with nothing in common stay two people", () => {
  const merged = mergeIdentities([
    { name: "Ivo Lind", email: "ivo.lind@x.com" },
    { name: "Pia Ro Sand", email: "piaro.sand@x.com" },
  ]);
  assert.equal(merged.length, 2);
});

test("a work email's local part is a name, and joins the two spellings of one person", () => {
  // The only thing that connects these two records: `Alexandra Brook`
  // <alex.brook@…> is `alex.brook` in Slack, and the two display names have
  // nothing in common. Without this the person is two cards — a Jira one with
  // all their work and a Slack one with all their conversations.
  const merged = mergeIdentities([
    { name: "Alexandra Brook", email: "alex.brook@x.com", jira_account_id: "j7", channels: { jira: 1 } },
    { name: "alex.brook", slack_id: "U7", channels: { slack: 14 } },
  ]);
  assert.equal(merged.length, 1);
  assert.equal(merged[0].name, "Alexandra Brook", "the full name still wins the label");
  assert.deepEqual(merged[0].channels, { jira: 1, slack: 14 });
  // It must not drag in someone whose NAME merely resembles another's address.
  assert.equal(
    mergeIdentities([
      { name: "Dana Hughes", email: "dana@x.com" },
      { name: "Sam Reyes", email: "sam@x.com" },
    ]).length,
    2
  );
});

test("a GitHub login joins the display name it is a squashing of", () => {
  const merged = mergeIdentities([
    { name: "Ivo Lind", email: "ivo.lind@x.com", channels: { jira: 3 } },
    { name: "ivolind", github_login: "ivolind", channels: { github: 5 } },
  ]);
  assert.equal(merged.length, 1);
  assert.deepEqual(merged[0].channels, { jira: 3, github: 5 });
});

test("closeness is share-of-the-busiest, and me never sets the bar", () => {
  const scored = scoreCloseness([
    { name: "Me", is_me: true, channels: { slack: 1000 }, sources: [] },
    { name: "A", channels: { slack: 10, github: 4 }, sources: [] },
    { name: "B", channels: { slack: 5 }, sources: [] },
  ]);
  const [me, a, b] = scored;
  assert.equal(a.closeness, 70, "top of both channels: 40 + 30");
  assert.equal(b.closeness, 20, "half of A's Slack, no PRs");
  assert.ok(a.close && a.closeness >= CLOSE_SCORE);
  assert.equal(me.close, false, "the user is never their own close colleague");
  assert.ok(me.closeness > 0, "but is still scored, so the card has a shape");
  assert.deepEqual(a.why, ["10 Slack threads", "4 pull requests"]);
  assert.deepEqual(scoreCloseness([{ name: "C", channels: {}, sources: [] }])[0].why, []);
});

test("one loud machine account would crush every human's score", () => {
  // Why `withoutMachines` runs BEFORE `scoreCloseness` and not after: the score
  // is a share of the busiest person in each channel, so whoever is still in
  // the list sets the denominator. `github-actions` had 172 pull requests on
  // this board and an alerting app 348 Slack threads.
  const humans = [
    { name: "Me", is_me: true, channels: {}, sources: [] },
    { name: "A", channels: { slack: 20, github: 40 }, sources: [] },
    { name: "B", channels: { slack: 12 }, sources: [] },
  ];
  const clean = scoreCloseness(humans);
  assert.equal(clean[1].closeness, 70, "the busiest human tops both channels");
  assert.equal(clean[2].closeness, 24, "a quieter colleague still clears the close cut");
  assert.equal(clean[2].close, true);

  const withBots = scoreCloseness([
    ...humans,
    { name: "alertbot", channels: { slack: 348 }, sources: [] },
    { name: "github-actions", channels: { github: 172 }, sources: [] },
  ]);
  assert.ok(withBots[1].closeness < 20, "the same person now scores below the close cut");
  assert.equal(withBots[2].close, false, "and the quieter one drops off the page");
});

test("load reads as a plate, not a number", () => {
  assert.equal(loadLabel(0), "free");
  assert.equal(loadLabel(2), "light");
  assert.equal(loadLabel(5), "steady");
  assert.equal(loadLabel(9), "busy");
  assert.equal(loadLabel(10), "heavy");
});

test("work rolls up to epics, newest first, and an orphan is its own line", () => {
  const items = rollUpWork(
    [
      { key: "ABC-1", title: "a", parent_key: "ABC-100", updated_at: 10 },
      { key: "ABC-2", title: "b", parent_key: "ABC-100", updated_at: 30 },
      { key: "ABC-3", title: "standalone", parent_key: null, updated_at: 20 },
    ],
    new Map([["ABC-100", "The migration"]])
  );
  assert.deepEqual(
    items.map((i) => [i.key, i.title, i.count, i.is_epic]),
    [
      ["ABC-100", "The migration", 2, true],
      ["ABC-3", "standalone", 1, false],
    ]
  );
  // An epic whose card the board has never seen falls back to a ticket title.
  const [orphanEpic] = rollUpWork([{ key: "ABC-9", title: "only title", parent_key: "ABC-404", updated_at: 1 }]);
  assert.equal(orphanEpic.title, "only title");
  assert.equal(rollUpWork([{ key: "A", title: "t", parent_key: null, updated_at: 1 }], new Map(), 0).length, 0);
});
