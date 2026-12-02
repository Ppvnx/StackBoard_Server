// People summaries — the decisions (lib/people_summary_pure.mjs). No host: who
// is summarised alone, how much one call carries, and which parts of a model's
// answer are allowed onto the page.
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  BUDGET,
  budgetItems,
  hashItems,
  parseSummaries,
  pickTier,
  renderPeople,
} from "../lib/people_summary_pure.mjs";

const item = (kind, where, text, at = 1) => ({ kind, where, who: null, text, link: null, at });

test("the sprint is the default list, and the user's two lists edit it", () => {
  assert.equal(pickTier("dana", true, { individual: [], grouped: [] }), "individual");
  assert.equal(pickTier("sam", false, { individual: [], grouped: [] }), "group");
  assert.equal(pickTier("sam", false, { individual: ["sam"], grouped: [] }), "individual", "added by hand");
  assert.equal(pickTier("dana", true, { individual: [], grouped: ["dana"] }), "group", "a sprint-mate taken out");
  assert.equal(pickTier("dana", true, { individual: ["dana"], grouped: ["dana"] }), "group", "grouped wins");
  assert.equal(pickTier("dana", true, undefined), "individual", "no settings is the default");
});

test("a budget caps each source separately, newest first, and hands out references", () => {
  const raw = [
    ...Array.from({ length: 5 }, (_, i) => item("meeting", `Standup ${i}`, "x".repeat(900), i)),
    item("ticket", "PEO-1", "Checkout retries", 3),
  ];
  const cut = budgetItems(raw, "group");
  assert.deepEqual(cut.map((c) => c.ref), ["M1", "M2", "J1"]);
  assert.equal(cut.filter((c) => c.kind === "meeting").length, BUDGET.group.perKind, "meetings did not crowd the ticket out");
  assert.equal(cut.find((c) => c.ref === "M1").where, "Standup 4", "the newest meeting is M1");
  assert.ok(cut.find((c) => c.ref === "M1").text.length <= BUDGET.group.meetingClip);
  assert.ok(budgetItems(raw, "individual").length > cut.length, "one person alone carries more");
});

test("the hash is the content, not the clock", () => {
  const a = [item("ticket", "PEO-1", "Checkout retries", 1)];
  assert.equal(hashItems(a), hashItems([{ ...a[0], at: 999, link: "https://x" }]));
  assert.notEqual(hashItems(a), hashItems([{ ...a[0], text: "Checkout retries, now with backoff" }]));
});

const people = [
  { tag: "P1", name: "Dana Li", items: budgetItems([item("ticket", "PEO-1", "Checkout retries"), item("slack", "#pay", "backoff is in")], "individual") },
  { tag: "P2", name: "Sam Wu", items: budgetItems([item("pr", "acme/web#4", "Opened: tax rounding")], "group") },
];

test("the prompt leads every record with the reference it must be cited by", () => {
  const text = renderPeople(people);
  assert.match(text, /^## P1 — Dana Li$/m);
  assert.match(text, /^\[J1\] ticket · PEO-1 · /m);
  assert.match(text, /^\[G1\] pr · acme\/web#4 · /m);
});

test("an item that cites nothing it was given never reaches the page", () => {
  const reply = [
    '{"p":"P1","headline":"On checkout retries","items":[' +
      '{"title":"Checkout retries","summary":"Adding backoff.","refs":["J1","S1","S9"]},' +
      '{"title":"Invented migration","summary":"Not in the records.","refs":["J7"]},' +
      '{"title":"No receipts","summary":"Nothing cited."}]}',
    '{"p":"P2","headline":"Tax rounding","items":[{"title":"Tax rounding","summary":"A fix.","refs":["J1"]}]}',
    '{"p":"P9","headline":"Nobody asked","items":[{"title":"x","summary":"y","refs":["J1"]}]}',
  ].join("\n");
  const got = parseSummaries(reply, people, 5);
  assert.deepEqual([...got.keys()], ["P1"], "P2 cited a ticket it was never handed; P9 was never asked about");
  assert.deepEqual(got.get("P1").items, [
    { title: "Checkout retries", summary: "Adding backoff.", refs: ["J1", "S1"] },
  ]);
});

test("an answer cut off mid-line loses that line and nothing else", () => {
  const reply =
    '```json\n{"p":"P1","headline":"On checkout","items":[{"title":"Retries","summary":"s","refs":["J1"]}]}\n' +
    '{"p":"P2","headline":"Tax rou';
  const got = parseSummaries(reply, people, 5);
  assert.deepEqual([...got.keys()], ["P1"]);
  assert.equal(parseSummaries("the model apologised instead", people, 5).size, 0);
});

test("a group row is held to the group's item limit", () => {
  const reply =
    '{"p":"P1","headline":"h","items":[' +
    '{"title":"a","summary":"","refs":["J1"]},{"title":"b","summary":"","refs":["S1"]},{"title":"c","summary":"","refs":["J1"]}]}';
  assert.equal(parseSummaries(reply, people, BUDGET.group.maxItems).get("P1").items.length, 2);
});
