/**
 * What the Sessions page is allowed to show, and what it is allowed to revive.
 *
 * Three rules, one per way a session can end up without a live PTY:
 *   - explicit user Stop        → HIDDEN (auto_resume_suppressed)
 *   - automatic close           → VISIBLE, never self-resumes (idle_closed)
 *   - anything else (crash,     → VISIBLE, resumes on view
 *     dropped PTY, restart)
 *
 * The rules themselves are the client's — they moved into the React UI's
 * `sessionsData.ts` and its resumers, which went with that UI (the native
 * client reimplements them in Dart). What survives here, and what this test
 * still guards, is the HOST half: the wire carries every input those rules read.
 * A client can only derive "hide a stopped session, keep an auto-closed one"
 * from the task resource if `auto_resume_suppressed` and `idle_closed` actually
 * cross it.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import Database from "better-sqlite3";
import { DB_PATH, api, startHost, stopHost } from "./helpers/host.mjs";
import { moveTask, seedRepo, seedTask } from "./helpers/seed.mjs";

let host;
let task;

/** listTasks() memoises for 50ms — let a direct DB write become visible. */
const settle = () => new Promise((r) => setTimeout(r, 80));

function setFlags({ suppressed = 0, idleClosed = 0 }) {
  const db = new Database(DB_PATH);
  try {
    db.prepare(
      "UPDATE task SET auto_resume_suppressed = ?, idle_closed = ? WHERE id = ?"
    ).run(suppressed, idleClosed, task.id);
  } finally {
    db.close();
  }
  return settle();
}

describe("Sessions page visibility + auto-resume", () => {
  before(async () => {
    host = await startHost();
    const repo = await seedRepo();
    task = await seedTask({ title: "Dormant session fixture", repoIds: [repo.id] });
    // A dormant session = restorable column + a saved conversation + a usable
    // cwd. The fixture's workspace is use_worktree=0, so the repo path is it.
    const db = new Database(DB_PATH);
    try {
      db.prepare("UPDATE task SET claude_session_id = ? WHERE id = ?").run(
        "sessions-visibility-fixture",
        task.id
      );
    } finally {
      db.close();
    }
    await moveTask(task.id, "in_progress");
  });
  after(async () => stopHost(host));

  it("both park flags reach the client on the task resource", async () => {
    await setFlags({});
    let t = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(t.auto_resume_suppressed, false);
    assert.equal(t.idle_closed, false);
    await setFlags({ suppressed: 1, idleClosed: 1 });
    t = await api(`/api/v2/tasks/${task.id}`);
    assert.equal(t.auto_resume_suppressed, true, "a user Stop must be readable over HTTP");
    assert.equal(t.idle_closed, true, "an automatic close must be readable over HTTP");
  });
});
