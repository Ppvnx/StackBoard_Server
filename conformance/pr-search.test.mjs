/**
 * The pure half of `lib/pr_search.mjs` — how three `gh search prs` results
 * become one deduped, relation-tagged list. The fetch itself is a live gh
 * subprocess (exercised for its CONTRACT by test/api-v2/integrations.test.mjs);
 * this pins the merge hermetically, with no gh and no clock.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { mergeInvolving } from "../lib/pr_search.mjs";

const row = (url, over = {}) => ({
  url,
  number: 1,
  title: "t",
  author: { login: "alice" },
  repository: { nameWithOwner: "Org/repo" },
  isDraft: false,
  state: "open",
  createdAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-02T00:00:00Z",
  labels: [{ name: "bug", color: "ff0000" }],
  ...over,
});

describe("mergeInvolving", () => {
  it("maps a search row onto the wire shape", () => {
    const [pr] = mergeInvolving([{ relation: "mine", rows: [row("u1")] }]);
    assert.equal(pr.url, "u1");
    assert.equal(pr.author, "alice");
    assert.equal(pr.repo, "Org/repo");
    assert.equal(pr.is_draft, false);
    assert.deepEqual(pr.labels, [{ name: "bug", color: "ff0000" }]);
    assert.equal(pr.created_at, Date.parse("2026-01-01T00:00:00Z"));
    assert.equal(pr.updated_at, Date.parse("2026-01-02T00:00:00Z"));
    assert.deepEqual(pr.relations, {
      mine: true,
      review_requested: false,
      team_review_requested: false,
    });
  });

  it("dedupes by url and UNIONS the relations across searches", () => {
    const merged = mergeInvolving([
      { relation: "mine", rows: [row("u1")] },
      { relation: "review_requested", rows: [row("u1")] },
      { relation: "team_review_requested", team: "Org/team-a", rows: [row("u1")] },
    ]);
    assert.equal(merged.length, 1, "the same url must not split into two rows");
    assert.deepEqual(merged[0].relations, {
      mine: true,
      review_requested: true,
      team_review_requested: true,
    });
    assert.deepEqual(merged[0].teams, ["Org/team-a"]);
  });

  it("collects every team that requested review, without duplicates", () => {
    const [pr] = mergeInvolving([
      { relation: "team_review_requested", team: "Org/a", rows: [row("u1")] },
      { relation: "team_review_requested", team: "Org/b", rows: [row("u1")] },
      { relation: "team_review_requested", team: "Org/a", rows: [row("u1")] },
    ]);
    assert.deepEqual(pr.teams, ["Org/a", "Org/b"]);
  });

  it("sorts newest-updated first, url breaking ties", () => {
    const merged = mergeInvolving([
      {
        relation: "mine",
        rows: [
          row("b", { updatedAt: "2026-01-01T00:00:00Z" }),
          row("a", { updatedAt: "2026-06-01T00:00:00Z" }),
          row("c", { updatedAt: "2026-06-01T00:00:00Z" }),
        ],
      },
    ]);
    assert.deepEqual(
      merged.map((p) => p.url),
      ["a", "c", "b"]
    );
  });

  it("tolerates missing fields (a row with only a url)", () => {
    const [pr] = mergeInvolving([{ relation: "mine", rows: [{ url: "u1" }] }]);
    assert.equal(pr.author, null);
    assert.equal(pr.repo, "");
    assert.equal(pr.created_at, null);
    assert.deepEqual(pr.labels, []);
    assert.deepEqual(pr.teams, []);
  });

  it("skips rows with no url and an empty search set", () => {
    assert.deepEqual(mergeInvolving([]), []);
    assert.deepEqual(mergeInvolving([{ relation: "mine", rows: [{ title: "x" }] }]), []);
  });
});
