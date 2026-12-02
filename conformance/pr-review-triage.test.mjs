/**
 * The pr_review noise gate — the `pr_feedback_triage` one-shot, which used to run
 * inside `lib/poller.ts` before `pr.review_received` was emitted and is now the
 * FIRST STEP of the builtin `pr_review` flow, so it is on the canvas and editable.
 *
 * Source-level, like pr-review-bot-allowlist.test.mjs: the gate's one real
 * decision needs an LLM, so what is testable — and what actually breaks — is
 * the WIRING around it. Both failure modes are silent: a gate that fails
 * CLOSED drops review feedback on a timeout (or when the agent is switched
 * off), and a drop that forgets to advance the dedup mark re-judges (and
 * re-bills) the same comment every tick.
 */
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { describe, it } from "node:test";

const poller = readFileSync(new URL("../lib/poller.ts", import.meta.url), "utf8");
const agents = readFileSync(new URL("../lib/agents.ts", import.meta.url), "utf8");
const engine = readFileSync(new URL("../lib/flow_engine.ts", import.meta.url), "utf8");

/** The builtin pr_review flow's source, as `builtinFlows` declares it. */
const prReviewFlow = (() => {
  const start = agents.indexOf('id: "pr_review",\n      name: "PR review"');
  assert.ok(start > 0, "the pr_review builtin flow is gone from lib/agents.ts");
  const end = agents.indexOf('builtin: "pr_review"', start);
  return agents.slice(start, end);
})();

describe("pr_review feedback triage", () => {
  it("is the flow's first step, and the wake is gated on its verdict", () => {
    const triage = prReviewFlow.indexOf('agentId: "pr_feedback_triage"');
    const wake = prReviewFlow.indexOf('actionId: "wake_task"');
    assert.ok(triage > 0 && wake > 0, "the flow must carry both steps");
    assert.ok(triage < wake, "the triage must run before the wake");
    // parseOneshotOutputs stringifies a boolean output, so the verdict is the
    // STRING "false" — gating on the boolean would never drop anything.
    assert.match(
      prReviewFlow.slice(wake - 200, wake + 200),
      /gate: \{ key: "actionable", not_equals: "false" \}/,
      "the wake must gate on actionable ≠ \"false\""
    );
  });

  it("fails open: a timed-out, unparseable or switched-off triage still wakes", () => {
    // A failed step leaves NO output; only `not_equals` passes a missing key.
    assert.match(engine, /g\.not_equals !== undefined \? v !== g\.not_equals/);
    // optional: an errored triage continues to the wake instead of aborting.
    assert.match(prReviewFlow, /agentId: "pr_feedback_triage" \},[\s\S]*?optional: true/);
    // skip_if_disabled: a switched-off triage is skipped, not a halt — the
    // default halt would turn "stop filtering" into "stop waking on reviews".
    assert.match(prReviewFlow, /agentId: "pr_feedback_triage" \},[\s\S]*?skip_if_disabled: true/);
    assert.match(engine, /if \(res\.disabled\) \{\s*\n\s*if \(step\.skip_if_disabled\) continue;/);
  });

  it("a dropped batch completes the flow, so the dedup mark advances", () => {
    // The listener keys the mark off the flow's `ok`, which must mean "the chain
    // completed" — a gate that stops the chain is a decision, not a failure —
    // or every non-actionable review would be re-judged (and re-billed) every tick.
    const listener = engine.slice(engine.indexOf('eventBus.on("pr.review_received"'));
    assert.match(listener, /if \(handled\?\.ok\) markPrLastReviewHandled\(p\.prUrl, p\.handledThrough\)/);
    const exec = engine.slice(engine.indexOf("async function execFlow"), engine.indexOf("async function runFlow"));
    assert.match(exec, /let ok = true;/);
    // Only a required failure or a disabled halt clear it; the gate-stop path does not.
    assert.equal((exec.match(/ok = false;/g) ?? []).length, 2);
    assert.match(
      exec,
      /if \(!pass\) \{\s*\n\s*if \(step\.optional\) continue;\s*\n\s*break;\s*\n\s*\}/,
      "a gate that stops the chain must not clear ok"
    );
    // runMatching reports that `ok`, not the first step's.
    assert.match(engine, /const \{ ok \} = await execFlow\(f, taskId, values, opts\.reason, depth\);/);
  });

  it("the poller no longer judges — it emits and the flow decides", () => {
    assert.doesNotMatch(poller, /prFeedbackActionable/);
    assert.doesNotMatch(poller, /pr_feedback_triage"/);
    assert.match(poller, /eventBus\.emit\("pr\.review_received"/);
  });

  it("a persisted pr_review override that predates the step is healed", () => {
    // The live board had a stored one-step override (flipping `enabled` on a
    // builtin snapshots its chain), so without this the triage would have
    // silently vanished from the one machine it was built on.
    const heal = agents.slice(agents.indexOf("Self-heal a persisted pr_review override"));
    assert.match(heal, /agentId === "pr_feedback_triage"\)\s*\n\s*\)/);
    assert.match(heal, /pr\.steps = \[\{ \.\.\.triage \}, \.\.\.pr\.steps\];/);
    assert.match(heal, /if \(!wake\.gate\) wake\.gate = \{ \.\.\.seedGate \};/);
  });

  it("ships the pr_feedback_triage builtin with a boolean verdict", () => {
    assert.match(agents, /id: "pr_feedback_triage"/);
    assert.match(agents, /\{ key: "actionable", type: "boolean" \}/);
    assert.match(agents, /builtin: "pr_feedback_triage"/);
    // The triage agent names a ROLE, not a launcher: `launcher_roles` decides
    // what one-shots run on, in one place. It must be a ONE-SHOT role — an
    // interactive one resolves to a CLI launcher, which cold-boots `claude -p`
    // and hangs past any one-shot timeout (resolveOneshotLauncher guards the
    // rest, but a wrong role here would be a wrong default for the whole class).
    assert.match(
      agents,
      /launcher_role: "oneshot_\w+",\s*\n\s*system_prompt: PR_TRIAGE_SYSTEM/
    );
  });
});
