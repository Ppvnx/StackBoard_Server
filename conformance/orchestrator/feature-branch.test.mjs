/**
 * The feature-branch contract: an orchestrator project delivers as ONE merge.
 *
 * The regression these pin was hit for real. Cards were cut from the repo
 * default and merged straight back into it, so a project put half-finished work
 * on master for as long as it ran. Turning the branch on WITHOUT teaching the
 * agents about it is just as broken the other way — the verifier checks out the
 * repo default, does not find the merged work, and fails a card that is fine.
 * Both halves are asserted here.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const read = (f) => readFileSync(join(root, f), "utf8");
const prompts = read("lib/orchestratorPrompts.ts");
const orchestrator = read("lib/orchestrator.ts");
const dispatch = read("lib/orchestrator_dispatch.ts");

describe("orchestrator feature branch", () => {
  it("never sends a stage agent to the repo default branch", () => {
    assert.equal(
      prompts.includes("<default-branch>"),
      false,
      "a stage prompt still points an agent at origin/<default-branch> — it would verify the wrong tree"
    );
  });

  it("supplies base_branch for every template that asks for it", () => {
    // renderKickoff ships an unknown {var} VERBATIM into the agent's first turn,
    // so a template referencing {base_branch} with no matching var would tell an
    // agent to check out a branch literally named "{base_branch}".
    assert.ok(prompts.includes("{base_branch}"), "templates should reference the feature branch");
    const supplied = (orchestrator.match(/base_branch:/g) ?? []).length;
    assert.ok(supplied >= 5, `only ${supplied} kickoff builders supply base_branch; every user must`);
  });

  it("cuts cards from the feature branch, not the repo default", () => {
    const card = orchestrator.slice(orchestrator.indexOf("export async function createChildCard"));
    assert.ok(
      card.includes("baseBranch: featureBranch"),
      "createChildCard must pass the feature branch as each card workspace's base"
    );
  });

  it("ensures the branch exists before the first worker is dispatched", () => {
    const plan = orchestrator.slice(orchestrator.indexOf("export function finalizePlan"), orchestrator.indexOf("export function finalizePlan") + 600);
    assert.ok(
      plan.includes("ensureProjectFeatureBranch"),
      "finalizePlan must ensure the branch — the first worker's `git worktree add` needs it on origin"
    );
  });

  it("takes an explicit branch, so a project can target a release train", () => {
    const tasks = read("lib/tasks.ts");
    assert.ok(
      tasks.includes("enabled: boolean | string"),
      "setEpicIntegrationBranch must accept an explicit branch name, not just a toggle"
    );
  });

  it("re-points existing cards when the branch is edited after creation", () => {
    // Editing the branch only rewrites the epic's own field. Every card already
    // planned still carries the base it was created with, so without this the
    // setting changes the label and nothing else — cards keep cutting worktrees
    // from the repo default.
    assert.ok(
      orchestrator.includes("export function applyFeatureBranchToCards"),
      "changing the branch must reach the project's cards"
    );
    // Both PATCHes that can set it — the task's and the project's. (M1-F22
    // retired app/api/tasks/[id]; /api/v2 is the whole surface now.)
    for (const rel of ["app/api/v2/tasks/[id]/route.ts", "app/api/v2/projects/[id]/route.ts"]) {
      assert.ok(
        read(rel).includes("applyFeatureBranchToCards"),
        `${rel}: the PATCH that edits the branch must apply it to the cards`
      );
    }
    const fn = orchestrator.slice(orchestrator.indexOf("export function applyFeatureBranchToCards"));
    assert.ok(
      fn.slice(0, fn.indexOf("\n}\n")).includes("default_base"),
      "clearing the branch must fall back to the repo default, so turning it OFF is as complete as turning it on"
    );
  });

  it("does not charge the card for a stop the switch itself performed", () => {
    // The switch stops every live session on purpose. Without a reset the
    // relaunch inherits whatever respawn budget the card had already spent, so a
    // healthy worker stopped by a switch parks on its first hiccup — which is
    // exactly what happened to M0-F5 the first time this shipped.
    const fn = orchestrator.slice(
      orchestrator.indexOf("export function applyFeatureBranchToCards"),
      orchestrator.indexOf("export function applyFeatureBranchToCards") + 2600
    );
    assert.ok(
      /respawns:\s*0/.test(fn),
      "switching must hand every card a clean respawn budget"
    );
  });

  it("files the epic in Done when the project delivers", () => {
    // Nothing else ever moves the epic. Left in In Progress (a RESTORABLE_COLUMN)
    // its dormant stage-agent session keeps a tile on the Sessions page forever.
    const start = dispatch.indexOf('updateProject(epicId, { status: "done" });');
    assert.ok(start > 0, "a passing audit must mark the project done");
    const after = dispatch.slice(start, start + 800);
    assert.ok(
      /moveTask\(epicId, "done"\)/.test(after),
      "marking the project done must also move the epic card to the Done column"
    );
  });

  it("opens the final PR but never merges it", () => {
    assert.ok(dispatch.includes("openProjectIntegrationPr"), "a passing audit must open the feature PR");
    const start = dispatch.indexOf("function openProjectIntegrationPr");
    const body = dispatch.slice(start, dispatch.indexOf("\n}\n", start));
    assert.equal(
      /"merge"/.test(body),
      false,
      "the cascade must NOT merge the feature PR — that final review is the human gate"
    );
  });
});
