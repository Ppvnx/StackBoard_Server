// Ask review through a Slack workflow — which channel uses one, and the
// payload its webhook trigger takes (lib/review_workflow.mjs).
//
// The failure mode is a 400 from Slack with nothing posted anywhere, so the
// template's two hazards are pinned here: a value that would break the JSON if
// it were substituted before the parse, and a channel written with or without
// its `#`.
import { test } from "node:test";
import assert from "node:assert/strict";
import { workflowFor, workflowPayload } from "../lib/review_workflow.mjs";

const WF = {
  url: "https://hooks.slack.com/triggers/T1/222/abc",
  channel: "#infra-integrations-pr-reviews",
  body: '{"pr_link": "{pr_link}", "description": "{pr_title}", "team": "Integrations"}',
};

test("a workflow fires only for its own channel", () => {
  assert.equal(workflowFor([WF], "infra-integrations-pr-reviews"), WF);
  assert.equal(workflowFor([WF], "#Infra-Integrations-PR-Reviews"), WF);
  assert.equal(workflowFor([WF], "#eng-reviews"), null);
  // No channel pinned ⇒ every channel; no url ⇒ post a message as before.
  assert.equal(workflowFor([{ ...WF, channel: "" }], "#eng-reviews").url, WF.url);
  assert.equal(workflowFor([{ ...WF, url: "  " }], "#eng-reviews"), null);
  assert.equal(workflowFor([], "#eng-reviews"), null);
  assert.equal(workflowFor(undefined, "#eng-reviews"), null);
});

test("each channel picks its own entry, and a nameless one is the fallback", () => {
  // The gap this list exists for: two review queues, each with its own form,
  // whose triggers declare DIFFERENT variable names.
  const ops = { url: "https://hooks.slack.com/triggers/T1/333/ops", channel: "#eng-ops-reviews", body: '{"link": "{pr_link}"}' };
  const any = { url: "https://hooks.slack.com/triggers/T1/444/any", channel: "", body: '{"pr": "{pr_link}"}' };
  const all = [WF, ops, any];
  assert.equal(workflowFor(all, "#eng-ops-reviews"), ops);
  assert.equal(workflowFor(all, "infra-integrations-pr-reviews"), WF);
  // Nothing names it ⇒ the fallback, whatever order the rows are in.
  assert.equal(workflowFor(all, "#something-else"), any);
  assert.equal(workflowFor([any, ops], "#eng-ops-reviews"), ops);
  // Drop the fallback and an unnamed channel posts a message again.
  assert.equal(workflowFor([WF, ops], "#something-else"), null);
});

test("values are substituted after the parse, so a title cannot break it", () => {
  const built = workflowPayload(WF.body, {
    pr_link: "https://github.com/Acme/infra/pull/7",
    pr_title: 'fix "quoting" in a\nmultiline title',
    repo: "infra",
    jira_key: "ABC-1",
  });
  assert.equal(built.ok, true);
  assert.deepEqual(built.payload, {
    pr_link: "https://github.com/Acme/infra/pull/7",
    description: 'fix "quoting" in a\nmultiline title',
    team: "Integrations",
  });
});

test("a missing placeholder renders empty rather than literal", () => {
  const built = workflowPayload('{"reference": "{jira_link}"}', {
    pr_link: "https://github.com/x/y/pull/1",
  });
  assert.equal(built.ok, true);
  assert.deepEqual(built.payload, { reference: "" });
});

test("a body that is not a JSON object is refused before Slack sees it", () => {
  for (const body of ["{not json", '["pr_link"]', "", "{}"]) {
    const built = workflowPayload(body, { pr_link: "u" });
    assert.equal(built.ok, false, body);
    assert.match(built.error, /workflow fields/);
  }
});
