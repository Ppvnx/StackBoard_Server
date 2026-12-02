// Regenerates internal/costs' golden from lib/claude_cost.ts + lib/costs.ts (read-only: jiti with the
// fs cache off; the DB, settings, worktrees and transcripts are a temp dir). TZ is pinned to UTC.
//
//   TZ=UTC STACKBOARD_TS=/path/to/StackBoard node internal/costs/testdata/gen/gen.mjs
import { appendFileSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

if (process.env.TZ !== "UTC") throw new Error("run with TZ=UTC");
const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to the TypeScript host checkout");
const here = dirname(fileURLToPath(import.meta.url));
const tmp = mkdtempSync(join(tmpdir(), "sb-costs-gen-"));
const WT = join(tmp, "worktrees");
const REPO = join(tmp, "repo");
const PROJ = join(tmp, "projects");
process.env.STACKBOARD_DB = join(tmp, "db.sqlite");
process.env.STACKBOARD_SETTINGS = join(tmp, "settings.json");
process.env.STACKBOARD_WORKTREES = WT;
process.env.STACKBOARD_CLAUDE_PROJECTS = PROJ;
const { createJiti } = await import(join(TS, "node_modules/jiti/lib/jiti.mjs"));
const jiti = createJiti(join(TS, "lib/"), { fsCache: false, moduleCache: true, interopDefault: true, alias: { "@/": join(TS, "/") } });
const cc = await jiti.import(join(TS, "lib/claude_cost.ts"));
const costs = await jiti.import(join(TS, "lib/costs.ts"));
const { getDb } = await jiti.import(join(TS, "lib/db.ts"));

const sub = (s) => s.replaceAll("{WT}", WT).replaceAll("{REPO}", REPO);
const unsub = (s) => s.replaceAll(PROJ, "{PROJ}").replaceAll(WT, "{WT}").replaceAll(REPO, "{REPO}");

const seed = [
  `INSERT INTO repo (id, name, path) VALUES (1, 'app', '{REPO}')`,
  `INSERT INTO task (id, title, jira_key, column_id) VALUES (1, 'Build it', 'SB-1', 'in_progress'), (2, 'Review', 'SB-2', 'backlog'), (3, 'Gone wt', 'SB-3', 'done')`,
  `INSERT INTO workspace (task_id, repo_id, worktree_path) VALUES (1, 1, '{WT}/SB-1/app')`,
  `INSERT INTO agent_run (id, task_id, claude_session_id, role) VALUES (1, 1, 'sess-a', NULL), (2, 2, 'sess-b', 'pr_review'), (3, 9, 'sess-del', NULL)`,
  `INSERT INTO aux_session (task_id, kind, label, cwd, claude_session_id) VALUES (1, 'claude', 'Untracked Claude Code 1', '{WT}/SB-1/app', 'sess-aux')`,
  `INSERT INTO manager_run (claude_session_id, task_id) VALUES ('sess-mgr', 2)`,
  `INSERT INTO oneshot_run (agent_id, task_id, started_at, duration_ms, ok, model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens) VALUES
     ('judge', 1, 4070995200, 10, 1, 'claude-haiku-4-5', 1000, 0, 200, 50),
     ('judge', NULL, 4071081600, 10, 1, 'gemini-3.5-flash-lite', 500, 0, 0, 20),
     ('groomer', NULL, 4071081600, 10, 1, NULL, NULL, NULL, NULL, NULL),
     ('titler', NULL, 4071081600, 10, 1, 'fireworks/llama', 100, 0, 0, 10)`,
];
const db = getDb();
db.pragma("foreign_keys = OFF");
for (const q of seed) db.exec(sub(q));

const ts = (d, h) => `2099-01-0${d}T${String(h).padStart(2, "0")}:00:00.000Z`;
const asst = (o) => JSON.stringify({ type: "assistant", ...o });
const files = {
  "-wt-a/sess-a.jsonl": [
    JSON.stringify({ type: "user", cwd: "{WT}/SB-1/app", timestamp: ts(1, 1) }),
    asst({ requestId: "r1", timestamp: ts(1, 2), message: { model: "claude-opus-5", usage: { input_tokens: 10, output_tokens: 5, cache_read_input_tokens: 1000, cache_creation_input_tokens: 300 } } }),
    asst({ requestId: "r1", timestamp: ts(1, 2), message: { model: "claude-opus-5", usage: { input_tokens: 10, output_tokens: 5, cache_read_input_tokens: 1000, cache_creation_input_tokens: 300 } } }),
    asst({ requestId: "r2", timestamp: ts(2, 3), message: { model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0", usage: { input_tokens: 7, output_tokens: 9, cache_creation: { ephemeral_1h_input_tokens: 40, ephemeral_5m_input_tokens: 2 }, cache_creation_input_tokens: 42 } } }),
    asst({ uuid: "u3", message: { model: "claude-fable-5-1", usage: { input_tokens: 1, output_tokens: 2, cache_read_input_tokens: 4000 } } }),
  ],
  "-wt-b/sess-b.jsonl": [asst({ cwd: "/somewhere/else", requestId: "b1", timestamp: ts(3, 4), message: { model: "claude-opus-4-1", usage: { input_tokens: 100, output_tokens: 100 } } })],
  "-wt-b/sess-aux.jsonl": [asst({ requestId: "x1", timestamp: ts(3, 5), message: { model: "claude-haiku-4-5", usage: { input_tokens: 3, output_tokens: 3 } } })],
  "-wt-b/sess-mgr.jsonl": [asst({ requestId: "m1", timestamp: ts(2, 5), message: { model: "claude-sonnet-5", usage: { input_tokens: 30, output_tokens: 3 } } })],
  "-gone/sess-gone.jsonl": [asst({ cwd: "{WT}/SB-3/app/sub", requestId: "g1", timestamp: ts(1, 6), message: { model: "claude-opus-5", usage: { input_tokens: 50, output_tokens: 5 } } })],
  "-local/sess-local.jsonl": [asst({ cwd: "{REPO}/pkg", requestId: "l1", timestamp: ts(2, 7), message: { model: "mystery-model", usage: { input_tokens: 70, output_tokens: 7 } } })],
  "-other/sess-other.jsonl": [asst({ cwd: "/private/tmp/x", requestId: "o1", timestamp: ts(3, 8), message: { model: "claude-opus-5", usage: { input_tokens: 1, output_tokens: 1 } } })],
  "-other/sess-del.jsonl": [asst({ requestId: "d1", timestamp: ts(3, 9), message: { model: "claude-opus-5", usage: { input_tokens: 2, output_tokens: 2 } } })],
};
mkdirSync(PROJ, { recursive: true });
const written = {};
for (const [rel, lines] of Object.entries(files)) {
  mkdirSync(join(PROJ, dirname(rel)), { recursive: true });
  written[rel] = lines.map(sub).join("\n") + "\n";
  writeFileSync(join(PROJ, rel), written[rel]);
}
// A partial tail: a line still being written is left for the next pass.
const tail = asst({ requestId: "r9", timestamp: ts(3, 10), message: { model: "claude-opus-5", usage: { input_tokens: 1000, output_tokens: 1 } } });
appendFileSync(join(PROJ, "-wt-a/sess-a.jsonl"), tail.slice(0, 40));
symlinkSync(join(PROJ, "-wt-a"), join(PROJ, "-wt-a-link")); // inside the root: walked once

// scanned_bytes in placeholder units (the temp paths' lengths vary): the consumed prefix, un-substituted.
const rows = () => getDb().prepare(`SELECT claude_session_id, path, cwd, scanned_bytes, last_request_id, started_at, ended_at, by_day FROM session_cost ORDER BY claude_session_id`).all().map((r) => {
  r.scanned_bytes = Buffer.byteLength(unsub(readFileSync(r.path).subarray(0, r.scanned_bytes).toString("utf8")));
  return JSON.parse(unsub(JSON.stringify(r)));
});
const scan1 = await cc.scanTranscripts();
const afterFirst = rows();
// Resume: the tail completes, and the straddled request repeats once more.
appendFileSync(join(PROJ, "-wt-a/sess-a.jsonl"), tail.slice(40) + "\n" + tail + "\n");
const scan2 = await cc.scanTranscripts();
const afterSecond = rows();
const priced = costs.syncRunCosts();
const runCosts = getDb().prepare(`SELECT id, cost_usd FROM agent_run ORDER BY id`).all();
const report = costs.costReport("all");
delete report.window;
const keys = ["claude-opus-4-5-20251101", "global.anthropic.claude-fable-5-1", "arn:aws:bedrock:us-east-1:1:inference-profile/us.anthropic.claude-opus-4-1-20250805-v1:0", "gemini-3.5-flash-lite-preview", "gemini-3.5-flash", "claude-opus-4-20250514", "  ", "Claude-Haiku-4-5:2", "mystery"];
writeFileSync(join(here, "..", "golden.json"), JSON.stringify({
  seed, files: Object.fromEntries(Object.entries(files).map(([k, ls]) => [k, ls.join("\n") + "\n"])), tail,
  scan1: { files: scan1.files, scanned: scan1.scanned }, afterFirst,
  scan2: { files: scan2.files, scanned: scan2.scanned }, afterSecond,
  priced, runCosts, report: JSON.parse(unsub(JSON.stringify(report))),
  gemini: costs.geminiSpendSince(0),
  rateKeys: Object.fromEntries(keys.map((k) => [k, cc.rateKey(k)])),
}, null, 1) + "\n");
