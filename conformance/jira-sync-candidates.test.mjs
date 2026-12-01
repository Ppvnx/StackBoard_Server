import { test } from "node:test";
import assert from "node:assert/strict";
import Database from "better-sqlite3";

// Guards the candidate-selection predicate in `runJiraSyncPass` (lib/jira_sync.ts):
// the archive pass now includes local SB- tasks, but must keep excluding
// orchestrator-managed ones (epics AND cards carry a non-null `orchestrator`
// blob). Archiving a done card would strand it from listTasksByParentKey ->
// listTasks (which drops archived rows) and break the delivery report.
// Kept identical to the source query; a divergence here means the guard moved.
const CANDIDATES_SQL =
  `SELECT jira_key FROM task WHERE jira_key NOT LIKE 'SB-%' OR orchestrator IS NULL`;

test("archive pass includes plain SB- tasks but not orchestrator epics/cards", () => {
  const db = new Database(":memory:");
  db.exec(`CREATE TABLE task (jira_key TEXT, orchestrator TEXT)`);
  const ins = db.prepare(`INSERT INTO task (jira_key, orchestrator) VALUES (?, ?)`);
  ins.run("ABC-101", null);        // real Jira task — always a candidate
  ins.run("SB-1", null);           // plain local task — now included
  ins.run("SB-2", '{"kind":"project"}'); // orchestrator epic — excluded
  ins.run("SB-3", '{"kind":"child"}');   // orchestrator card  — excluded

  const got = db.prepare(CANDIDATES_SQL).all().map((r) => r.jira_key).sort();
  assert.deepEqual(got, ["ABC-101", "SB-1"]);
});

// The archive DECISION, mirrored the same way (a divergence here means the rule
// moved). The invariant: a task being worked is never archived, whatever Jira
// says — `isDone` can come from the ticket alone while the card is mid-run, and
// archiving one hides a live card from the board + sessions grid and
// deprovisions its worktree. Same test in reverse restores a working row.
const decide = ({ column, archived = 0, jiraDone = false, onBoard = false, live = false }) => {
  const working = column === "in_progress" || column === "in_testing" || live;
  const isDone = !working && (column === "done" || jiraDone);
  if (isDone && !onBoard) return archived ? "keep" : "archive";
  if (archived && (onBoard || working)) return "unarchive";
  return "keep";
};

test("a worked task is never archived, and is restored if it already was", () => {
  // The real case: ABC-793's flow-started card — ticket closed in Jira and off
  // the board, card parked in awaiting_user_action with a live session PTY.
  assert.equal(decide({ column: "awaiting_user_action", jiraDone: true, live: true }), "keep");
  assert.equal(
    decide({ column: "awaiting_user_action", archived: 1, live: true }),
    "unarchive"
  );
  assert.equal(decide({ column: "in_progress", jiraDone: true }), "keep");
  assert.equal(decide({ column: "in_testing", jiraDone: true }), "keep");
  assert.equal(decide({ column: "in_progress", archived: 1 }), "unarchive");

  // Unchanged: a parked, done, off-board ticket still archives, and one that
  // came back onto the board is still restored.
  assert.equal(decide({ column: "done" }), "archive");
  assert.equal(decide({ column: "in_review", jiraDone: true }), "archive");
  assert.equal(decide({ column: "done", onBoard: true }), "keep");
  assert.equal(decide({ column: "in_review", archived: 1, onBoard: true }), "unarchive");
});

// The mirror pass's JQL (lib/jira.ts `projectIssuesJql`). Mirrored, not
// imported — lib/ is TypeScript — so a divergence here means the query moved.
//
// What it guards is the whole reason `builtin:jira-sync` can run every 5
// minutes: the full form is a paged scan (up to 20 requests), the `sinceMinutes`
// form is normally ONE request returning nothing. Lose the `updated >=` clause
// and the cron silently becomes a scan-per-tick against Jira's rate limiter.
//
// The full pass is scoped to the board's purpose — the ACTIVE sprint plus the
// user's own tickets. The incremental one stays project-wide: it is the only
// pass that sees a ticket leave the scope (reassigned away, pulled out of the
// sprint), and `shouldFile` below keeps it from filing out-of-scope cards.
const SCOPE =
  "((sprint in openSprints() AND sprint not in futureSprints()) OR assignee = currentUser())";
const jql = (projectKey, sinceMinutes) =>
  `project = "${projectKey}"${
    sinceMinutes ? ` AND updated >= "-${Math.ceil(sinceMinutes)}m"` : ` AND ${SCOPE}`
  } ORDER BY updated DESC`;

test("a full pass asks for the sprint + my tickets; an incremental one bounds by time", () => {
  assert.equal(jql("ING"), `project = "ING" AND ${SCOPE} ORDER BY updated DESC`);
  assert.equal(
    jql("ING", 15),
    'project = "ING" AND updated >= "-15m" ORDER BY updated DESC'
  );
  // Jira's relative-date JQL takes whole minutes, so a fractional window must
  // round UP — rounding down would leave a hole the next pass never revisits.
  assert.match(jql("ING", 0.5), /-1m/);
  // 0 is not a window — it is the full pass (`sinceMinutes` left unset).
  assert.equal(jql("ING", 0), jql("ING"));
});

// Whether a pass files a NEW card for an issue (runJiraSyncPass's insert
// branch). The full pass's JQL is already scoped; the incremental one is not.
const shouldFile = ({ sinceMinutes, inSprint, assignee, me }) =>
  !(sinceMinutes && !inSprint && (!me || assignee !== me));

test("an incremental pass files only sprint tickets and my own", () => {
  const inc = { sinceMinutes: 15, me: "acc-me" };
  assert.equal(shouldFile({ ...inc, inSprint: true, assignee: "acc-other" }), true);
  assert.equal(shouldFile({ ...inc, inSprint: false, assignee: "acc-me" }), true);
  assert.equal(shouldFile({ ...inc, inSprint: false, assignee: "acc-other" }), false);
  assert.equal(shouldFile({ ...inc, inSprint: false, assignee: null }), false);
  // Identity unknown: sprint tickets only, until the full pass (whose JQL says
  // currentUser() itself) brings in the rest.
  assert.equal(shouldFile({ ...inc, me: null, inSprint: false, assignee: null }), false);
  assert.equal(shouldFile({ ...inc, me: null, inSprint: true, assignee: null }), true);
  // The full pass files whatever its scoped JQL returned.
  assert.equal(shouldFile({ inSprint: false, assignee: "acc-other", me: null }), true);
});

// The archive sweep decides what to archive from a key's ABSENCE in the fetched
// set, so it may only ever see a FULL fetch. This pins the gate rather than the
// sweep: an incremental pass must not reach it at all.
test("the archive sweep runs on a full pass only", () => {
  const sweeps = (sinceMinutes) => !sinceMinutes;
  assert.equal(sweeps(undefined), true);
  assert.equal(sweeps(15), false);
});

// The COLUMN decision for an issue the board already has (`runJiraSyncPass`'s
// update branch). Mirrored, not imported — lib/ is TypeScript — so a divergence
// here means the rule moved.
//
// The bug it pins: this used to read `hasSession ? local : isDone ? "done" :
// "backlog"`, so every non-done Jira status collapsed to Backlog. A card with no
// agent_run that the user had moved to Obsolete was dragged back to Backlog on
// the next pass — every 5 minutes, forever (ABC-1157). The 9 columns map onto 5
// Jira statuses and "Blocked" alone is the target of three of them, so the
// ticket cannot say which column the user picked; the local column is the
// better record.
//
// The second bug it pins: a card an agent had run was exempt from the done pull
// altogether, so a ticket closed in Jira left its card in Obsolete / In Review
// on the board for good (ABC-756). Now a done ticket pulls its card to Done
// like a drag — the only done status that does not is the one `status_map`
// maps `obsolete` to ("Won't Do"), which by default is unmapped (the Acme
// preset maps it to "Blocked") and so inert.
// `null` = the sync leaves the column alone.
const columnFor = ({ column, jiraDone = false, status = "Done", obsoleteStatus = "Blocked" }) =>
  jiraDone
    ? status === obsoleteStatus
      ? "obsolete"
      : "done"
    : column === "done"
    ? "backlog"
    : null;

test("an inbound sync never drags a user's column back to backlog", () => {
  // The report: moved to Obsolete, no session, ticket sits in "Blocked"
  // (category `indeterminate`, so jiraDone is false). It stays put.
  assert.equal(columnFor({ column: "obsolete" }), null);
  // Every other user-chosen column is equally sticky; these all read as
  // "backlog" before the fix.
  for (const c of ["blocked", "in_review", "awaiting_user_action", "pending_done"]) {
    assert.equal(columnFor({ column: c }), null);
  }
});

test("a ticket closed in Jira pulls its card to Done from any column (ABC-756)", () => {
  for (const c of ["obsolete", "in_progress", "in_review", "blocked", "awaiting_user_action"]) {
    assert.equal(columnFor({ column: c, jiraDone: true }), "done");
  }
  // "Won't Do" is a done CATEGORY but agrees with obsolete rather than meaning
  // the work shipped — only when the user has mapped obsolete to it.
  assert.equal(
    columnFor({ column: "in_review", jiraDone: true, status: "Won't Do", obsoleteStatus: "Won't Do" }),
    "obsolete"
  );
  assert.equal(columnFor({ column: "in_review", jiraDone: true, status: "Won't Do" }), "done");
});

test("Jira still promotes to done, and a reopened ticket still comes back", () => {
  assert.equal(columnFor({ column: "backlog", jiraDone: true }), "done");
  assert.equal(columnFor({ column: "in_review", jiraDone: true }), "done");
  // Reopened in Jira: `done` was itself derived from the ticket, so it is the
  // one column the ticket may still take back.
  assert.equal(columnFor({ column: "done", jiraDone: false }), "backlog");
  assert.equal(columnFor({ column: "done", jiraDone: true }), "done");
  // Backlog with a non-done ticket is still backlog (the common no-op).
  assert.equal(columnFor({ column: "backlog" }), null);
});
