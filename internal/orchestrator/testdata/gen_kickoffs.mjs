// Golden kickoff renders: the TS renderKickoff (lib/orchestrator.ts, copied verbatim) over every
// orchestrator kickoff template with a few var sets. Run: node testdata/gen_kickoffs.mjs > testdata/kickoffs.json
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

function renderKickoff(template, vars) {
  const truthy = (key) => {
    const v = vars[key];
    return typeof v === "string" ? v.trim() !== "" : Boolean(v);
  };
  let out = template;
  for (let pass = 0; pass < 10; pass++) {
    const next = out.replace(
      /\{([#^])([a-z0-9_]+)\}([\s\S]*?)\{\/\2\}/g,
      (_m, op, key, body) => ((op === "#") === truthy(key) ? body : "")
    );
    if (next === out) break;
    out = next;
  }
  return out
    .replace(/\{([a-z0-9_]+)\}/g, (m, key) => (key in vars ? String(vars[key]) : m))
    .replace(/\n{3,}/g, "\n\n")
    .trim();
}

const prompts = join(dirname(fileURLToPath(import.meta.url)), "..", "..", "agents", "prompts");
const names = ["discovery", "review", "design", "plan", "worker", "pr_review", "verify", "audit", "keeper"];
const varSets = [
  {},
  { title: "T", goal: "G", greenfield: true, repo_names: "a, b", prd_path: "docs/prds/x.md", refine: false, mission: true,
    mission_path: "docs/prds/x.master.md", phase_label: "M2 (two)", phase_outcome: "o", phases_done: "M1 — a (delivered)",
    mission_refine: false, roadmap_status: "", round: 2, max_rounds: 3, phase_prds: "`a`, `b`", base_branch: "epic/sb-1",
    design_path: "docs/prds/x.design.md", asset_gen: true, image_command: "/bin/img", split_command: "", icon_split: false,
    phase_id: "M2", feature_id: "F1", description: "d", verification: "v", spec: "s", multi_repo: true, asset_card: true,
    action_card: false, delivers: "D1, D2", blocker_answers: "- Q: q\n  A: a", contract: "- D1: s", project_key: "SB-1", project_id: 7 },
  { refine: true, mission_refine: true, roadmap_status: "M1: active, scoped", greenfield: false, asset_gen: false,
    icon_split: true, split_command: "/bin/split", action_card: true, asset_card: false, multi_repo: false, mission: false,
    blocker_answers: "", design_path: "", spec: "", round: 1, base_branch: "main" },
];
const out = [];
for (const n of names) {
  const tpl = readFileSync(join(prompts, `${n}_kickoff_template.md`), "utf8");
  for (const vars of varSets) out.push({ name: n, vars, want: renderKickoff(tpl, vars) });
}
process.stdout.write(JSON.stringify(out, null, 1) + "\n");
