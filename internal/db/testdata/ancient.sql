-- The oldest shape: task still carries its own UNIQUE `key` column, so the first boot rebuilds the
-- table with foreign keys OFF (children must survive the DROP) — keeping only the eleven columns the
-- rebuild names, exactly as the TypeScript host does; the second boot re-adds the rest.

CREATE TABLE repo (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  path TEXT NOT NULL UNIQUE,
  default_base TEXT NOT NULL DEFAULT 'main',
  remote_url TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO repo VALUES (1, 'alpha', '/src/alpha', 'main', NULL, 1000);

CREATE TABLE task (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  key TEXT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  column_id TEXT NOT NULL DEFAULT 'backlog',
  jira_key TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  updated_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO task VALUES (1, 'K-1', 'First', 'desc', 'in_progress', 'SB-1', 1000, 2000);
INSERT INTO task VALUES (2, 'K-2', 'Second', '', 'blocked', 'SB-2', 1100, 2100);
INSERT INTO task VALUES (3, 'K-3', 'Third', '', 'done', 'SB-3', 1200, 2200);

CREATE TABLE workspace (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  repo_id INTEGER NOT NULL REFERENCES repo(id) ON DELETE RESTRICT,
  worktree_path TEXT,
  branch_name TEXT,
  base_branch TEXT NOT NULL DEFAULT 'main',
  status TEXT NOT NULL DEFAULT 'pending',
  use_worktree INTEGER NOT NULL DEFAULT 1
);
INSERT INTO workspace VALUES (1, 1, 1, '/wt/SB-1/alpha', 'sb/SB-1', 'main', 'ready', 1);
INSERT INTO workspace VALUES (2, 3, 1, '/wt/SB-3/alpha', 'sb/SB-3', 'main', 'ready', 0);

CREATE TABLE agent_run (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  status TEXT NOT NULL DEFAULT 'running',
  started_at INTEGER NOT NULL DEFAULT (unixepoch()),
  ended_at INTEGER,
  exit_reason TEXT,
  cost_usd REAL,
  duration_ms INTEGER
);
INSERT INTO agent_run VALUES (1, 3, 'completed', 1300, 1400, 'exit', 1.5, 100000);
INSERT INTO agent_run VALUES (2, 1, 'running', 1500, NULL, NULL, NULL, NULL);

CREATE TABLE notification (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  run_id INTEGER,
  type TEXT NOT NULL,
  title TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  read_at INTEGER
);
INSERT INTO notification VALUES (1, 3, 1, 'session_ready', 'Ready', 1400, NULL);
