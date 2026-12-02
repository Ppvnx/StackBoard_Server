#!/usr/bin/env node
// Regenerates pure_golden.json: lib/people_merge.mjs and lib/people_summary_pure.mjs (plain .mjs, run
// read-only from the TypeScript checkout) over the cases below.
//
//   node internal/people/testdata/gen_pure_golden.mjs /path/to/StackBoard > internal/people/testdata/pure_golden.json
import path from "node:path";

const ts = process.argv[2];
if (!ts) throw new Error("usage: gen_pure_golden.mjs <StackBoard checkout>");
const M = await import(path.resolve(ts, "lib/people_merge.mjs"));
const S = await import(path.resolve(ts, "lib/people_summary_pure.mjs"));
const out = {};
out.normalise = [
  ["Jane Doe", []], ["jane.doe@acme.example", []], ["janedoe-acme", ["-acme"]], ["Jane-Doe", []], [null, []],
  ["acme", ["-acme"]], ["ÉLodie Ünal", []], ["@handle", []], ["x@y", ["-y"]], ["janedoe-ACME", ["-Acme", "-other"]],
].map(([n, s]) => ({ name: n, suffixes: s, out: M.normaliseName(n, s) }));
const R = (o) => o;
const mergeCases = [
  [[
    { name: "Janet Doe", email: "jane.doe@acme.example", jira_account_id: "j1", channels: { jira: 2 }, sources: ["jira"], last_seen: 5 },
    { name: "Jane Doe", email: "jane.doe@acme.example", slack_id: "U1", avatar: "a.png", channels: { slack: 9 }, sources: ["slack"], last_seen: 9 },
    { name: "janedoe-acme", github_login: "janedoe-acme", channels: { github: 4 }, sources: ["github"] },
  ], ["-acme"]],
  [[
    { name: "Eleanor Quill", email: "nora.quill@x.com", name_rank: 2, channels: { jira: 4 } },
    { name: "Nora Quill", slack_id: "U4", name_rank: 0, channels: { slack: 18 } },
  ], []],
  [[ { name: "alex.brook", slack_id: "U7", name_rank: 0 }, { name: "Alexandra Brook", email: "alex.brook@x.com", name_rank: 2 } ], []],
  [[ { name: "ted.marsh", slack_id: "U9", channels: { slack: 3 } }, { name: "Ted Marsh", channels: { meetings: 7 } } ], []],
  [[ { name: "Ted Marsh", slack_id: "U9" }, { name: "ted.marsh", slack_id: "U9" } ], []],
  [[ { name: "Ivo Lind", email: "ivo.lind@x.com" }, { name: "Pia Ro Sand", email: "piaro.sand@x.com" } ], []],
  [[ { name: "Dana Hughes", email: "dana@x.com" }, { name: "Sam Reyes", email: "sam@x.com" } ], []],
  [[
    { name: "A", is_me: true, slack_id: "UME", github_login: "me-gh", email: "me@x.com", jira_account_id: "jme", sources: ["jira","slack","github"] },
    { name: "UZED", name_rank: 99, slack_id: "UZED", team: true, sources: ["slack"] },
    { name: "Zed Q", slack_id: "UZED", name_rank: 0, channels: { slack: 2 }, last_seen: 7 },
    { name: "zedq", github_login: "zedq", name_rank: 3, channels: { github: 1 }, last_seen: 3 },
    { name: "me-gh", github_login: "me-gh", name_rank: 3, channels: { github: 2 } },
    { name: "Bo B", channels: { meetings: 1 }, sources: ["meet"], name_rank: 1 },
    { name: "", channels: { meetings: 1 } },
    { name: "", channels: { meetings: 2 } },
  ], ["-acme"]],
];
out.merge = mergeCases.map(([recs, suf]) => ({ records: recs, suffixes: suf, out: M.mergeIdentities(recs, suf) }));
const scoreCases = [
  [{ name: "Me", is_me: true, channels: { slack: 1000 }, sources: [] }, { name: "A", channels: { slack: 10, github: 4 }, sources: [] }, { name: "B", channels: { slack: 5 }, sources: [] }],
  [{ name: "C", channels: {}, sources: [] }],
  [{ name: "Me", is_me: true, channels: {}, sources: [] }, { name: "A", channels: { slack: 20, github: 40 }, sources: [] }, { name: "B", channels: { slack: 12 }, sources: [] },
   { name: "alertbot", channels: { slack: 348 }, sources: [] }, { name: "gh", channels: { github: 172, meetings: 1, jira: 1 }, sources: [] }],
  [{ name: "X", channels: { slack: 1, jira: 0 } }, { name: "Y", channels: { slack: 3, meetings: 2, jira: 1 } }],
];
out.score = scoreCases.map((ps) => ({ people: ps, out: M.scoreCloseness(ps).map((p) => ({ closeness: p.closeness, close: p.close, why: p.why })) }));
out.load = [0, 1, 2, 3, 5, 6, 9, 10, -1].map((n) => [n, M.loadLabel(n)]);
out.rollup = [
  { tickets: [
      { key: "ABC-1", title: "a", parent_key: "ABC-100", updated_at: 10 },
      { key: "ABC-2", title: "b", parent_key: "ABC-100", updated_at: 30 },
      { key: "ABC-3", title: "standalone", parent_key: null, updated_at: 20 },
      { key: "ABC-4", title: "c", parent_key: "ABC-404", updated_at: 30 },
      { key: "ABC-5", title: "d", parent_key: null, updated_at: 5 },
      { key: "ABC-6", title: "e", parent_key: null, updated_at: 1 },
    ], epics: [["ABC-100", "The migration"]], limit: 4 },
  { tickets: [{ key: "A", title: "t", parent_key: null, updated_at: 1 }], epics: [], limit: 0 },
].map((c) => ({ ...c, out: M.rollUpWork(c.tickets, new Map(c.epics), c.limit) }));
const item = (kind, where, text, at = 1) => ({ kind, where, who: null, text, link: null, at });
out.tiers = [["dana", true, { individual: [], grouped: [] }], ["sam", false, { individual: [], grouped: [] }], ["sam", false, { individual: ["sam"], grouped: [] }],
  ["dana", true, { individual: [], grouped: ["dana"] }], ["dana", true, { individual: ["dana"], grouped: ["dana"] }], ["dana", true, null]]
  .map(([id, sp, cfg]) => ({ id, in_sprint: sp, cfg, out: S.pickTier(id, sp, cfg ?? undefined) }));
const raw = [
  ...Array.from({ length: 5 }, (_, i) => item("meeting", `Standup ${i}`, "x ".repeat(700), i)),
  item("ticket", "PEO-1", "  Checkout\n\nretries  ", 3), item("ticket", "PEO-2", "é".repeat(600), null),
  item("slack", "#c", "a\tb", 3), item("pr", "acme/w#1", "Opened", 2), item("email", "Re: x", "hello", 9), item("other", "?", "q", 4),
];
out.budget = ["group", "individual"].map((tier) => ({ tier, items: raw, out: S.budgetItems(raw, tier) }));
out.hash = [[item("ticket", "PEO-1", "Checkout retries", 1)], [], [item("slack", "a|#b", "ü 🤖", 1), item("pr", "x", "y", 2)]].map((items) => ({ items, out: S.hashItems(items) }));
const people = [
  { tag: "P1", name: "Dana Li", items: S.budgetItems([item("ticket", "PEO-1", "Checkout retries", Date.UTC(2026, 10, 20)), item("slack", "#pay", "backoff is in", 0)], "individual") },
  { tag: "P2", name: "Sam Wu", items: S.budgetItems([item("pr", "acme/web#4", "Opened: tax rounding", Date.UTC(2026, 0, 2, 23))], "group") },
];
out.render = { people, out: S.renderPeople(people) };
const replies = [
  ['{"p":"P1","headline":"On checkout retries","items":[{"title":"Checkout retries","summary":"Adding backoff.","refs":["J1","S1","S9","J1"]},{"title":"Invented","summary":"x","refs":["J7"]},{"title":"No receipts","summary":"Nothing cited."}]}',
   '{"p":"P2","headline":"Tax rounding","items":[{"title":"Tax rounding","summary":"A fix.","refs":["J1"]}]}',
   '{"p":"P9","headline":"Nobody asked","items":[{"title":"x","summary":"y","refs":["J1"]}]}'].join("\n"),
  '```json\n{"p":"P1","headline":"On checkout","items":[{"title":"Retries","summary":"s","refs":["J1"]}]}\n{"p":"P2","headline":"Tax rou',
  "the model apologised instead",
  'x {"p":"P1","headline":"  ' + "h".repeat(300) + '  ","items":[{"title":"' + "t".repeat(100) + '","summary":null,"refs":["J1"]},{"title":"   ","refs":["S1"]},{"title":"b","summary":42,"refs":["S1"]}]},\n{"p":"P1","headline":"later wins","items":[{"title":"c","summary":"","refs":["S1"]}]}',
  '{"p":"P2","headline":"   ","items":[{"title":"a","refs":["G1"]}]}\n{"p":"P2","headline":"h","items":"nope"}\n{"p":2,"headline":"h","items":[]}',
];
out.parse = replies.flatMap((text) => [5, 2].map((max) => ({ text, max, out: [...S.parseSummaries(text, people, max)] })));
console.log(JSON.stringify(out, null, 1));
