import { test } from "node:test";
import assert from "node:assert/strict";
import Database from "better-sqlite3";

// Guards `absorbableMirror` (lib/tasks.ts), the predicate `adoptJiraKey` uses to
// decide whether the card already holding the Jira key is the mirror's own shell
// — deletable so the adopting SB- task can take the key — or a card somebody has
// worked, which is refused. Mirrored rather than imported (lib/ is TypeScript);
// a divergence here means the rule moved.
const SQL =
  `SELECT EXISTS(SELECT 1 FROM agent_run WHERE task_id = @id)
        + EXISTS(SELECT 1 FROM task_pr WHERE task_id = @id)
        + EXISTS(SELECT 1 FROM task_tracking_pr WHERE task_id = @id) AS n`;

function board() {
  const db = new Database(":memory:");
  db.exec(`
    CREATE TABLE task (id INTEGER PRIMARY KEY, jira_key TEXT NOT NULL UNIQUE,
                       orchestrator TEXT);
    CREATE TABLE agent_run (task_id INTEGER);
    CREATE TABLE task_pr (task_id INTEGER);
    CREATE TABLE task_tracking_pr (task_id INTEGER);
  `);
  return db;
}

const absorbable = (db, id, orchestrator) =>
  orchestrator ? false : db.prepare(SQL).get({ id }).n === 0;

test("the mirror's own shell is absorbable; a card with work of its own is not", () => {
  const db = board();
  const ins = db.prepare(`INSERT INTO task (id, jira_key, orchestrator) VALUES (?, ?, ?)`);
  ins.run(1, "ABC-1480", null); // what builtin:jira-sync filed — the common case
  ins.run(2, "ABC-2", null);
  ins.run(3, "ABC-3", null);
  ins.run(4, "ABC-4", null);
  ins.run(5, "ABC-5", '{"kind":"project"}');
  db.prepare(`INSERT INTO agent_run (task_id) VALUES (2)`).run();
  db.prepare(`INSERT INTO task_pr (task_id) VALUES (3)`).run();
  db.prepare(`INSERT INTO task_tracking_pr (task_id) VALUES (4)`).run();

  assert.equal(absorbable(db, 1, null), true);
  assert.equal(absorbable(db, 2, null), false); // has run a session
  assert.equal(absorbable(db, 3, null), false); // owns a PR
  assert.equal(absorbable(db, 4, null), false); // tracks a PR
  assert.equal(absorbable(db, 5, '{"kind":"project"}'), false); // an orchestrator project
});

// Why the shell has to be DELETED rather than left beside the adopting task:
// task.jira_key is UNIQUE, so both rows cannot hold ABC-1480 for even an instant.
test("two cards cannot hold the same key, so adopting must delete the shell", () => {
  const db = board();
  db.prepare(`INSERT INTO task (id, jira_key) VALUES (1, 'ABC-1480')`).run(); // the mirror's
  db.prepare(`INSERT INTO task (id, jira_key) VALUES (2, 'SB-152')`).run();  // the worked one
  const adopt = db.prepare(`UPDATE task SET jira_key = 'ABC-1480' WHERE id = 2`);
  assert.throws(() => adopt.run(), /UNIQUE/);
  db.prepare(`DELETE FROM task WHERE id = 1`).run();
  adopt.run();
  assert.equal(db.prepare(`SELECT jira_key FROM task WHERE id = 2`).get().jira_key, "ABC-1480");
});
