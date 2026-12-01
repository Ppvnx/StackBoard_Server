/**
 * Independent roadmap phases must actually build in PARALLEL.
 *
 * `docs/orchestrator.md` and CLAUDE.md both promise it, `startNextPhase` has the
 * pipeline-slot guard for it, and `MissionPhase.dependsOn` exists to express it —
 * but two bugs made it unreachable, and both are pinned here.
 *
 * 1. NOTHING EVER STARTED A SECOND PHASE. `startNextPhase` had exactly two
 *    callers, both HTTP routes. The cascade never called it, and a human clicking
 *    "Start next phase" naturally does so after a phase DELIVERS — by which point
 *    nothing overlaps. So a roadmap of independent phases still ran strictly
 *    sequentially and the feature was dead code. `finalize_plan` is the one
 *    moment a parallel start is possible (the slot opens exactly when the
 *    planning phase gains cards, and the planner session is stopped there), so
 *    that handler now tries.
 *
 * 2. STARTING ONE WOULD HAVE HALTED THE OTHER. The project has a single `status`
 *    field and the whole cascade gates on it via isBuildPhase/isCascadeActive.
 *    Both phase routes and startPlannerSession forced `status: "planning"` for
 *    the incoming planner, which would have stood the BUILDING sibling's dispatch
 *    down and stopped its cards dead. `startNextPhase` itself always got this
 *    right (`othersBuilding ? meta.status : "discovery"`); its callers clobbered
 *    it immediately afterwards.
 *
 * Source-level assertions, like the sibling orchestrator tests: exercising this
 * for real needs a live epic, a planner PTY and a card fan-out.
 */
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const root = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const read = (f) => readFileSync(join(root, f), "utf8");
const orchestrator = read("lib/orchestrator.ts");
const resume = read("lib/orchestrator_resume.ts");
const planRoute = read("app/api/mcp/plan/route.ts");
const phaseRouteV2 = read("app/api/v2/projects/[id]/phases/route.ts");

/** Body of a top-level `export function <name>`, to its column-0 close. */
const bodyOf = (src, name) => {
  const start = src.indexOf(`export function ${name}`);
  assert.ok(start > 0, `${name} should exist`);
  return src.slice(start).split("\n}\n")[0];
};

describe("orchestrator parallel phases", () => {
  it("finalize_plan tries to start the next ready phase", () => {
    // The single moment the slot is free AND the epic's session is idle.
    assert.match(
      planRoute,
      /startReadyPhase\(/,
      "finalize_plan must attempt a parallel start, or independent phases never overlap"
    );
  });

  it("the auto-start cannot undo the plan it follows", () => {
    // The cards are already dispatching by then; a throw here must not surface
    // as a failed finalize_plan.
    const idx = planRoute.indexOf("startReadyPhase(");
    const around = planRoute.slice(Math.max(0, idx - 300), idx + 300);
    assert.match(around, /try\s*{/, "the auto-start must be wrapped in try/catch");
  });

  it("startReadyPhase refuses when the epic session is busy", () => {
    // It spawns a planner on the epic; two would fight over one session.
    const body = bodyOf(resume, "startReadyPhase");
    assert.match(body, /liveRunIdForTask\(/);
    assert.match(body, /return null/);
  });

  it("but NOT when that session is merely the planner it just stopped", () => {
    // The regression that made the whole auto-start a silent no-op. finalize_plan
    // stops the planner one line before calling this, and a stopped run still
    // reads live until its PTY exits — so a bare `!== null` test always bailed.
    // Observed for real: M2 finalized 78 cards and M3 never started, with no
    // error logged, because the guard saw the dying planner as "busy".
    const body = bodyOf(resume, "startReadyPhase");
    assert.match(
      body,
      /isStopping\(/,
      "a just-stopped session must not count as busy, or the auto-start never fires"
    );
  });

  it("only phases whose dependencies are delivered can auto-start", () => {
    // The human delivery-report gate must survive for DEPENDENT phases; that is
    // entirely carried by phaseReady, which startNextPhase applies.
    const ready = bodyOf(orchestrator, "phaseReady");
    assert.match(ready, /dependsOn/);
    assert.match(ready, /"done"/);
    assert.match(bodyOf(orchestrator, "startNextPhase"), /phaseReady\(/);
  });

  it("a sibling planner never flips a BUILDING project to planning", () => {
    // The regression that would have halted the running phase. Every site that
    // sets "planning" for an incoming planner must first exclude the case where
    // another phase is mid-build.
    for (const [label, src] of [
      ["startPlannerSession", resume],
      ["the v2 phases route", phaseRouteV2],
    ]) {
      const idx = src.indexOf('status: "planning"');
      assert.ok(idx > 0, `${label} should still set planning somewhere`);
      const before = src.slice(Math.max(0, idx - 400), idx);
      assert.match(
        before,
        /otherPhaseBuilding\(/,
        `${label} must guard the planning flip with otherPhaseBuilding`
      );
    }
  });

  it("otherPhaseBuilding counts only ACTIVE phases that already carry cards", () => {
    // A card-less active phase is the one currently drafting/planning — it is
    // building nothing, so it must not pin the status and block its own flip.
    const body = bodyOf(orchestrator, "otherPhaseBuilding");
    assert.match(body, /status === "active"/);
    assert.match(body, /stamped\.has\(p\.id\)/);
    assert.match(body, /p\.id !== exceptPhaseId/);
  });
});
