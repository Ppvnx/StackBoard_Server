-- A board as an older TypeScript host left it: user_version 0, and every table that a later migration
-- reshapes still in its old shape, with rows for each data migration to move. Timestamps are small
-- on purpose — anything a migration stamps with unixepoch() is told apart by size in the tests.

CREATE TABLE repo (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  path TEXT NOT NULL UNIQUE,
  default_base TEXT NOT NULL DEFAULT 'main',
  remote_url TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  canonical_memory_dir TEXT
);
INSERT INTO repo VALUES (1, 'alpha', '/src/alpha', 'main', NULL, 1000, '/mem/alpha');
INSERT INTO repo VALUES (2, 'beta', '/src/beta', 'dev', 'git@example.com:o/beta.git', 1001, NULL);

CREATE TABLE task (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  column_id TEXT NOT NULL DEFAULT 'backlog',
  jira_key TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  updated_at INTEGER NOT NULL DEFAULT (unixepoch()),
  claude_session_id TEXT,
  judge_enabled INTEGER NOT NULL DEFAULT 0,
  judge_last_column TEXT,
  judge_last_source TEXT,
  review_pr_url TEXT,
  hidden_from_board INTEGER NOT NULL DEFAULT 0
);
INSERT INTO task VALUES (1, 'Ship it', '', 'done', 'SB-1', 1000, 2000, 'sess-1', 0, NULL, 'judge_manager', 'https://github.com/o/alpha/pull/1', 0);
INSERT INTO task VALUES (2, 'Parked', 'needs a human', 'blocked', 'SB-2', 1100, 2100, NULL, 1, 'blocked', 'judge', '   ', 1);
INSERT INTO task VALUES (3, 'Fresh', '', 'backlog', 'SB-3', 1200, 1200, NULL, 0, NULL, NULL, NULL, 0);
INSERT INTO task VALUES (4, 'Working', '', 'in_progress', 'SB-4', 1300, 2300, 'sess-4', 1, 'in_review', 'agent', NULL, 0);
INSERT INTO task VALUES (5, 'Done by PR', '', 'done', 'SB-5', 1400, 2400, NULL, 1, NULL, NULL, NULL, 0);
INSERT INTO task VALUES (6, 'From Slack', '', 'in_progress', 'SB-6', 1500, 2500, NULL, 1, NULL, NULL, NULL, 0);
INSERT INTO task VALUES (7, 'Done, nothing else', '', 'done', 'SB-7', 1600, 2600, NULL, 1, NULL, NULL, NULL, 0);

CREATE TABLE workspace (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  repo_id INTEGER NOT NULL REFERENCES repo(id) ON DELETE RESTRICT,
  worktree_path TEXT,
  branch_name TEXT,
  base_branch TEXT NOT NULL DEFAULT 'main',
  status TEXT NOT NULL DEFAULT 'pending'
);
-- A duplicate (task, repo) pair: the unique index must NOT be laid down over it.
INSERT INTO workspace VALUES (1, 1, 1, '/wt/SB-1/alpha', 'sb/SB-1', 'main', 'ready');
INSERT INTO workspace VALUES (2, 1, 1, '/wt/SB-1/alpha-2', 'sb/SB-1', 'main', 'ready');
INSERT INTO workspace VALUES (3, 4, 2, '/wt/SB-4/beta', 'sb/SB-4', 'dev', 'ready');

CREATE TABLE agent_run (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  status TEXT NOT NULL DEFAULT 'running',
  started_at INTEGER NOT NULL DEFAULT (unixepoch()),
  ended_at INTEGER,
  exit_reason TEXT,
  cost_usd REAL,
  duration_ms INTEGER,
  context_pct INTEGER
);
INSERT INTO agent_run VALUES (1, 1, 'completed', 1500, 1900, 'exit', 0.5, 400000, 42);
INSERT INTO agent_run VALUES (2, 1, 'completed', 1600, 1950, 'exit', 0.25, 350000, 10);
INSERT INTO agent_run VALUES (3, 4, 'running', 1700, NULL, NULL, NULL, NULL, NULL);
INSERT INTO agent_run VALUES (4, 4, 'paused', 1750, NULL, 'paused-by-user', NULL, NULL, NULL);
INSERT INTO agent_run VALUES (5, 4, 'killed', 1760, 1770, 'user', NULL, NULL, NULL);

CREATE TABLE aux_session (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  label TEXT NOT NULL,
  cwd TEXT NOT NULL,
  remote_host TEXT,
  launcher_name TEXT,
  claude_session_id TEXT,
  status TEXT NOT NULL DEFAULT 'running',
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  ended_at INTEGER
);
INSERT INTO aux_session VALUES (1, 4, 'shell', 'Terminal 1', '/wt/SB-4/beta', NULL, NULL, NULL, 'running', 1500, NULL);

CREATE TABLE task_pr (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  url TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  ask_review_slack_url TEXT,
  ask_review_channel TEXT,
  ask_review_ts TEXT,
  ask_review_channel_id TEXT,
  ask_review_at INTEGER,
  UNIQUE(task_id, url)
);
-- Two tasks asked for review of the same PR: only the most recent ask moves to pr_ask_review.
INSERT INTO task_pr VALUES (1, 1, 'https://github.com/o/alpha/pull/1', 1800, 'https://chat.example.com/a', '#reviews', '111.1', 'C1', 1810);
INSERT INTO task_pr VALUES (2, 5, 'https://github.com/o/alpha/pull/1', 1850, 'https://chat.example.com/b', '#reviews', '222.2', 'C1', 1860);
INSERT INTO task_pr VALUES (3, 5, 'https://github.com/o/alpha/pull/2', 1870, NULL, NULL, NULL, NULL, NULL);

CREATE TABLE task_document (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  url TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  UNIQUE(task_id, url)
);
INSERT INTO task_document VALUES (1, 4, 'https://wiki.example.com/page/1', 1500);

CREATE TABLE user_prompt (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  session_id TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO user_prompt VALUES (1, 4, 'sess-4', 1700);

CREATE TABLE injected_prompt (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  source TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO injected_prompt VALUES (1, 4, 'ci_failure', 1750);

CREATE TABLE pr_snapshot (
  url TEXT PRIMARY KEY,
  state TEXT,
  review_decision TEXT,
  merged_at TEXT,
  checked_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO pr_snapshot VALUES ('https://github.com/o/alpha/pull/1', 'MERGED', 'APPROVED', '2026-01-01T00:00:00Z', 1900);

CREATE TABLE run_snapshot (
  url TEXT PRIMARY KEY,
  status TEXT,
  conclusion TEXT,
  checked_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO run_snapshot VALUES ('https://github.com/o/alpha/actions/runs/9', 'completed', 'failure', 1900);

CREATE TABLE notification (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  run_id INTEGER,
  type TEXT NOT NULL,
  title TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  read_at INTEGER
);
CREATE INDEX idx_notification_created ON notification(created_at);
CREATE INDEX idx_notification_unread ON notification(read_at);
INSERT INTO notification VALUES (1, 1, NULL, 'session_ready', 'Ready', 1500, NULL);
INSERT INTO notification VALUES (2, 4, 3, 'pr_merged', 'Merged', 1600, 1700);

CREATE TABLE manager_decision (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  notification_id INTEGER,
  summary TEXT NOT NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO manager_decision VALUES (1, 1, 1, 'did nothing', 1600);

CREATE TABLE slack_activity (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  dedup_key TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL,
  channel TEXT NOT NULL,
  channel_name TEXT,
  author TEXT,
  author_name TEXT,
  text TEXT NOT NULL DEFAULT '',
  permalink TEXT,
  ts TEXT NOT NULL,
  thread_ts TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  fetched_at INTEGER NOT NULL DEFAULT (unixepoch()),
  read_at INTEGER,
  suggestion TEXT,
  jira_key TEXT
);
INSERT INTO slack_activity VALUES (1, 'C1:1.1', 'mention', 'C1', '#eng', 'U1', 'Someone', 'hi', 'https://chat.example.com/p/1', '1.1', NULL, 1000, 1000, NULL, NULL, 'SB-6');
INSERT INTO slack_activity VALUES (2, 'D1:2.2', 'dm', 'D1', NULL, 'U2', 'Other', 'yo', NULL, '2.2', NULL, 1100, 1100, 1200, NULL, 'SB-3');

CREATE TABLE slack_sent (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER REFERENCES task(id) ON DELETE SET NULL,
  task_key TEXT,
  channel TEXT NOT NULL,
  channel_name TEXT,
  text TEXT NOT NULL,
  thread_ts TEXT,
  ts TEXT,
  permalink TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO slack_sent VALUES (1, 1, 'SB-1', 'C1', '#eng', 'hello', NULL, '1.1', 'https://chat.example.com/p/2', 1500);

CREATE TABLE pr_comment (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER REFERENCES task(id) ON DELETE SET NULL,
  task_key TEXT,
  pr_url TEXT NOT NULL,
  body TEXT NOT NULL,
  path TEXT,
  line INTEGER,
  side TEXT,
  approve INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'pending',
  fire_at INTEGER,
  comment_url TEXT,
  error TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO pr_comment VALUES (1, 1, 'SB-1', 'https://github.com/o/alpha/pull/1', 'LGTM', NULL, NULL, NULL, 1, 'pending', 1600, NULL, NULL, 1500);
INSERT INTO pr_comment VALUES (2, 1, 'SB-1', 'https://github.com/o/alpha/pull/1', 'nit', 'a.go', 3, 'RIGHT', 0, 'sent', NULL, 'https://github.com/o/alpha/pull/1#c', NULL, 1510);

CREATE TABLE action_item (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  title TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL,
  source_ref TEXT NOT NULL,
  source_link TEXT,
  pr_url TEXT,
  repo_id INTEGER REFERENCES repo(id) ON DELETE SET NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  task_id INTEGER REFERENCES task(id) ON DELETE SET NULL,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  resolved_at INTEGER
);
INSERT INTO action_item VALUES (1, 'review_pr', 'Review', '', 'slack', '1:1.1', NULL, 'https://github.com/o/alpha/pull/9', NULL, 'pending', NULL, 1500, NULL);

CREATE TABLE priority_defer (
  ref TEXT PRIMARY KEY,
  at INTEGER NOT NULL DEFAULT (unixepoch())
);
INSERT INTO priority_defer VALUES ('task:3', 1500);

CREATE TABLE todo (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
  message TEXT NOT NULL,
  fire_at INTEGER NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  sent_at INTEGER,
  error TEXT
);
CREATE INDEX idx_todo_status_fire ON todo(status, fire_at);
INSERT INTO todo VALUES (1, 3, 'later', 5000, 'pending', 1500, NULL, NULL);

CREATE TABLE cron_job (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  key TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  schedule TEXT NOT NULL,
  command TEXT,
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  last_status TEXT,
  last_started_at INTEGER,
  last_ended_at INTEGER,
  last_exit_code INTEGER,
  last_log TEXT
);
INSERT INTO cron_job VALUES (1, 'builtin:session-sweep', 'builtin', 'Session sweep', '@every 30s', NULL, 1, 1000, 'success', 1100, 1101, 0, 'ok');
INSERT INTO cron_job VALUES (2, 'custom:a', 'command', 'A', '@every 5m', 'echo a', 1, 1000, NULL, NULL, NULL, NULL, NULL);
INSERT INTO cron_job VALUES (3, 'custom:b', 'command', 'B', '@every 2h', 'echo b', 0, 1000, NULL, NULL, NULL, NULL, NULL);
INSERT INTO cron_job VALUES (4, 'custom:c', 'command', 'C', '@every 90s', 'echo c', 1, 1000, NULL, NULL, NULL, NULL, NULL);
INSERT INTO cron_job VALUES (5, 'builtin:slack-activity', 'builtin', 'Slack activity', '*/15 * * * *', NULL, 1, 1000, NULL, NULL, NULL, NULL, NULL);
INSERT INTO cron_job VALUES (6, 'custom:d', 'command', 'D', '@every 7x', 'echo d', 1, 1000, NULL, NULL, NULL, NULL, NULL);
INSERT INTO cron_job VALUES (7, 'custom:e', 'command', 'E', '@EVERY 150S', 'echo e', 1, 1000, NULL, NULL, NULL, NULL, NULL);
INSERT INTO cron_job VALUES (8, 'custom:f', 'command', 'F', '@every 45s', 'echo f', 1, 1000, NULL, NULL, NULL, NULL, NULL);

CREATE TABLE oneshot_run (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  agent_id TEXT NOT NULL,
  flow_id TEXT,
  task_id INTEGER,
  started_at INTEGER NOT NULL DEFAULT (unixepoch()),
  duration_ms INTEGER NOT NULL,
  ok INTEGER NOT NULL,
  cached INTEGER NOT NULL DEFAULT 0,
  reason TEXT,
  outputs TEXT,
  launcher TEXT,
  model TEXT
);
INSERT INTO oneshot_run VALUES (1, 'judge', NULL, 4, 1500, 1200, 1, 0, NULL, '{}', 'api-haiku', 'haiku');

CREATE TABLE manager_run (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  claude_session_id TEXT,
  launcher TEXT,
  started_at INTEGER NOT NULL DEFAULT (unixepoch()),
  ended_at INTEGER,
  status TEXT NOT NULL DEFAULT 'running',
  task_id INTEGER,
  notification_id INTEGER
);
INSERT INTO manager_run VALUES (1, 'm-1', 'claude', 1400, 1450, 'completed', 1, 1);
INSERT INTO manager_run VALUES (2, 'm-2', 'claude', 1500, NULL, 'running', 4, 2);

-- Retired tables every migration drops.
CREATE TABLE agent_event (id INTEGER PRIMARY KEY, run_id INTEGER, payload TEXT);
INSERT INTO agent_event VALUES (1, 1, '{}');
CREATE TABLE feedback (id INTEGER PRIMARY KEY, task_id INTEGER, body TEXT);
INSERT INTO feedback VALUES (1, 1, 'meh');
CREATE TABLE push_subscription (id INTEGER PRIMARY KEY, endpoint TEXT NOT NULL);
INSERT INTO push_subscription VALUES (1, 'https://push.example.com/1');
