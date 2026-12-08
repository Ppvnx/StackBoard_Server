package db

// The multi-line SQL of lib/db.ts migrateSchema, copied byte for byte (a script lifted each template
// literal out of the TS file; the only escape in them is the \` pair in one comment, spliced below).
// Do NOT reformat: sqlite_master stores the text of every CREATE, indentation and comments included,
// and the TypeScript host matches the repo table's stored SQL against a regex. The fresh-schema test
// compares the result against a database the TS host migrated.
//
// One deliberate deviation: the example device label in fcm_device's column comment names a person
// in the TS source; this public repository uses a neutral one. It is a comment — SQLite ignores it and
// nothing reads it — and the goldens were recorded with the same comment scrubbed, so the tests stay
// byte-exact everywhere else.

// initSQL is lib/db.ts:118.
const initSQL = `
    CREATE TABLE IF NOT EXISTS repo (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      name TEXT NOT NULL,
      path TEXT NOT NULL UNIQUE,
      default_base TEXT NOT NULL DEFAULT 'main',
      remote_url TEXT,
      ci_ignore_checks TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    CREATE TABLE IF NOT EXISTS task (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      title TEXT NOT NULL,
      description TEXT NOT NULL DEFAULT '',
      column_id TEXT NOT NULL DEFAULT 'backlog',
      jira_key TEXT NOT NULL UNIQUE,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      updated_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    CREATE TABLE IF NOT EXISTS folder (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      name TEXT NOT NULL,
      color TEXT NOT NULL,
      position INTEGER NOT NULL DEFAULT 0,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    CREATE TABLE IF NOT EXISTS workspace (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      repo_id INTEGER NOT NULL REFERENCES repo(id) ON DELETE RESTRICT,
      worktree_path TEXT,
      branch_name TEXT,
      base_branch TEXT NOT NULL DEFAULT 'main',
      status TEXT NOT NULL DEFAULT 'pending',
      use_worktree INTEGER NOT NULL DEFAULT 1
    );

    CREATE TABLE IF NOT EXISTS agent_run (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      status TEXT NOT NULL DEFAULT 'running',
      started_at INTEGER NOT NULL DEFAULT (unixepoch()),
      ended_at INTEGER,
      exit_reason TEXT,
      cost_usd REAL,
      duration_ms INTEGER
    );

    -- Secondary, UNMANAGED sessions opened beside a task's managed run from the
    -- task page's "+" menu: extra Claude Code chats ('claude') or plain login
    -- shells ('shell'), launched in the task's worktree. Deliberately NOT in
    -- agent_run — the board's "latest run for task" lookups must never see them
    -- (they'd shadow the managed session, lock Start, mis-route the judge, …).
    -- Durable: the PTY lives on the daemon (negative key = -id), survives a
    -- server restart, and re-attaches on boot; this row persists the pane so a
    -- dead-PTY session resurfaces as a dormant, resumable entry. For 'claude'
    -- we own the session UUID (launched with --session-id) so resume is just
    -- claude --resume <claude_session_id> — no /rename, unlike the managed run.
    CREATE TABLE IF NOT EXISTS aux_session (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      kind TEXT NOT NULL,                       -- 'claude' | 'shell'
      label TEXT NOT NULL,                      -- "Untracked Claude Code 1" / "Terminal 1"
      cwd TEXT NOT NULL,
      remote_host TEXT,                          -- null = local
      launcher_name TEXT,                        -- 'claude' kind only; null = default
      claude_session_id TEXT,                    -- --session-id UUID ('claude' kind)
      status TEXT NOT NULL DEFAULT 'running',    -- 'running' | 'stopped'
      activity TEXT NOT NULL DEFAULT 'working',  -- 'working' | 'idle' | 'needs_input' (claude, via aux-hooks)
      last_user_prompt TEXT,                     -- most recent prompt to this pane (claude, via aux-hooks); backs its own Last-prompt bar
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      ended_at INTEGER
    );
    CREATE INDEX IF NOT EXISTS idx_aux_session_task ON aux_session(task_id);

    CREATE TABLE IF NOT EXISTS task_pr (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      url TEXT NOT NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      UNIQUE(task_id, url)
    );

    -- PRs a task TRACKS but does not own (e.g. a read-only review task). Unlike
    -- task_pr, the poller never drives the task's column off these, and many
    -- tasks may track the same url — the UNIQUE is per (task_id, url) only.
    -- Replaces the old task.review_pr_url column (migrated below).
    CREATE TABLE IF NOT EXISTS task_tracking_pr (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      url TEXT NOT NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      UNIQUE(task_id, url)
    );

    CREATE TABLE IF NOT EXISTS task_workflow_run (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      url TEXT NOT NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      UNIQUE(task_id, url)
    );

    -- Documents this task touched: a Confluence page, a Google Doc, a Notion
    -- page — either attached by hand on the task page, or recorded by the
    -- PostToolUse hook off whatever the agent's tool was acting on. URLs are
    -- stored canonical (no query, no fragment), which is what makes
    -- UNIQUE(task_id, url) collapse the same page reached by two links.
    CREATE TABLE IF NOT EXISTS task_document (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      url TEXT NOT NULL,
      -- The page's own name, resolved once from the host that owns it (today
      -- Confluence, through the Jira credentials — same site, same auth) and
      -- cached here. NULL = not resolved, which is every row on a host we have
      -- no credentials for; the client falls back to labelling by url.
      title TEXT,
      -- What an AGENT may do to this page: 'read' (the default — it may open it
      -- and nothing else) or 'write'. A published page is read by teammates the
      -- moment it exists, so publishing it is the user's decision, made per
      -- document on the task page. A row an agent CREATED lands 'read' like any
      -- other: writing a Confluence DRAFT is free, putting something where a
      -- teammate can read it is not.
      permission TEXT NOT NULL DEFAULT 'read',
      -- The row this one was COPIED FROM, so the pair reads as original/copy on
      -- the task page instead of as two unrelated pages with similar names.
      -- NULL = an original. ON DELETE SET NULL: dropping the original from the
      -- task must not take the copy (and the agent's write grant) with it.
      copy_of INTEGER REFERENCES task_document(id) ON DELETE SET NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      UNIQUE(task_id, url)
    );

    CREATE TABLE IF NOT EXISTS user_prompt (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      -- Text of the submitted prompt (capped by recordUserPrompt), backing the
      -- Toolbox → Prompts view. NULL for rows recorded before the column
      -- returned. The timestamped row is also the "user prompts" KPI.
      prompt_text TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- Auto Start prompt injections. Logged whenever the server-side event
    -- bus fires an Auto Start rule that writes a prompt into a task's PTY
    -- (today: ci_failure). 'source' is the rule key so future rules can be
    -- broken out by stat without a schema change.
    CREATE TABLE IF NOT EXISTS injected_prompt (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      source TEXT NOT NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      -- Set when recordUserPrompt claims this injection as the matching
      -- UserPromptSubmit (so it isn't double-counted as a user prompt). NULL =
      -- not yet claimed. One-shot: each injection masks at most one prompt.
      consumed_at INTEGER
    );

    -- Last-seen state of each tracked PR. The poller diffs the current gh
    -- response against this row to decide which transition events to emit.
    -- Survives restarts so we don't re-fire pr.merged the next boot.
    CREATE TABLE IF NOT EXISTS pr_snapshot (
      url TEXT PRIMARY KEY,
      state TEXT,
      review_decision TEXT,
      merged_at TEXT,
      checked_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- When each PR was last FETCHED. Split from pr_snapshot so the per-minute
    -- "still the same" tick moves a timestamp in a table of tiny rows (one
    -- page for the whole board) instead of rewriting every candidate's ~6 KB
    -- record — reviews and comments JSON included — to say nothing changed.
    -- pr_snapshot.checked_at still moves whenever the record itself does, so
    -- a reader takes the newer of the two (app/api/v2/prs/present.ts).
    CREATE TABLE IF NOT EXISTS pr_checked (
      url TEXT PRIMARY KEY,
      checked_at INTEGER NOT NULL
    );

    -- Last-seen state of each tracked workflow run. Same diffing strategy.
    CREATE TABLE IF NOT EXISTS run_snapshot (
      url TEXT PRIMARY KEY,
      status TEXT,
      conclusion TEXT,
      checked_at INTEGER NOT NULL DEFAULT (unixepoch()),
      event TEXT
    );

    -- Notification hub feed. One row per event-bus event we surface to the
    -- user (session finished / PR merged / CI failed) plus task-less ones like
    -- the "Test" button (task_id NULL). 'title' is the denormalized display
    -- string so the bell renders without joins; a non-null task_id is what the
    -- row links to. read_at NULL = unread. Cascades when the task is deleted.
    CREATE TABLE IF NOT EXISTS notification (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER REFERENCES task(id) ON DELETE CASCADE,
      run_id INTEGER,
      type TEXT NOT NULL,
      title TEXT NOT NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      read_at INTEGER,
      -- The action item this row ANNOUNCES, when the same condition filed one
      -- (lib/sso's Okta sign-in is the first). It is the task_id of a
      -- task-less notification: the Focus queue folds the row into that item
      -- exactly as it folds a card's notifications into the card, so the one
      -- row the user sees carries the ACT rather than a Mark read. No FK —
      -- action_item rows outlive nothing, and a deleted item should leave the
      -- announcement readable, not cascade it away.
      action_item_id INTEGER
    );

    -- Manager decisions. When a Manager session (lib/manager) acts on a
    -- notification about a task — injecting a reply, answering a question, or
    -- choosing to do nothing — it logs a one-line summary here via
    -- 'stackboard task decision'. Surfaced on the task's detail page so you can
    -- see what the Manager did on your behalf. notification_id links the row
    -- back to the notification that prompted it (NULL if recorded standalone).
    CREATE TABLE IF NOT EXISTS manager_decision (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      notification_id INTEGER,
      summary TEXT NOT NULL,
      -- Claude session id of the Manager run that logged this decision (NULL for
      -- decisions recorded before this was tracked, or outside a Manager). The
      -- run's transcript persists as <id>.jsonl under the Manager project dir,
      -- so the task page can deep-link the decision to the run that made it.
      manager_session_id TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- Slack activity feed — what the /slack page renders. The builtin cron
    -- 'slack-activity' pulls the user's recent mentions + DMs (search.messages)
    -- plus thread context (conversations.replies), upserting one row per Slack
    -- message keyed by dedup_key (channel:ts) so re-fetches never duplicate.
    -- 'suggestion' caches the AI draft JSON once the user clicks Suggest;
    -- 'jira_key' is set when the user creates an issue from the item (the agent
    -- never creates it). read_at NULL = still unread in the feed.
    CREATE TABLE IF NOT EXISTS slack_activity (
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
      -- Set when the user marks the conversation resolved; cleared again when a
      -- newer message that isn't the user's arrives (see upsertThread).
      resolved_at INTEGER,
      suggestion TEXT,
      jira_key TEXT,
      -- Full thread / recent-DM conversation as a JSON ThreadMessage[] (see
      -- lib/slack_activity). The feed renders this; suggestion reasons over it.
      messages TEXT,
      -- Newest message ts this conversation has been shown to the action-item
      -- proposer (lib/action_items). NULL = never asked.
      proposed_ts TEXT
    );
    CREATE INDEX IF NOT EXISTS idx_slack_activity_feed
      ON slack_activity(read_at, created_at DESC);

    -- Log of Slack messages an agent sent via the slack_post MCP tool. Purely a
    -- record for the /slack "Sent" view (which agent said what, where, when) —
    -- deliberately NOT surfaced in the notification hub. task_id/task_key snapshot
    -- the sending task (both null for a channel-less agent).
    CREATE TABLE IF NOT EXISTS slack_sent (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER REFERENCES task(id) ON DELETE SET NULL,
      task_key TEXT,
      channel TEXT NOT NULL,
      channel_name TEXT,
      text TEXT NOT NULL,
      thread_ts TEXT,
      ts TEXT,
      permalink TEXT,
      -- Send queue: automated posts sit 'pending' with a fire_at (auto-send time)
      -- until approved/cancelled or the queue sweep fires them. Immediate/manual
      -- sends are recorded 'sent' with a null fire_at. status: pending | sent |
      -- cancelled | failed.
      status TEXT NOT NULL DEFAULT 'sent',
      fire_at INTEGER,
      error TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );
    CREATE INDEX IF NOT EXISTS idx_slack_sent_feed
      ON slack_sent(created_at DESC);

    -- PR review queue. EVERY agent-authored effect on a pull request parks here
    -- as a 'pending' row with a fire_at (auto-post time), queued through the
    -- queue_pr_comment MCP tool and never run as a direct gh command
    -- (lib/outbound_guard). Mirrors the slack_sent send queue: approve (do it
    -- now), cancel, or let the per-minute pr-comment-queue-sweep cron do it.
    -- pr_url is the task's tracked review PR (its task_tracking_pr row) — the
    -- agent can't target another PR. path IS NULL ⇒ top-level; set ⇒ inline
    -- (path+line+side). comment_url holds the posted comment link.
    -- status: pending | sent | cancelled | failed.
    CREATE TABLE IF NOT EXISTS pr_comment (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER REFERENCES task(id) ON DELETE SET NULL,
      task_key TEXT,
      pr_url TEXT NOT NULL,
      body TEXT NOT NULL,
      path TEXT,
      line INTEGER,
      side TEXT,
      -- WHAT this row does to the PR when it fires, one of
      -- comment | reply | approve | request_changes | close | merge | resolve —
      -- see lib/pr_comment_queue's PR_ACTIONS. Everything but 'comment',
      -- 'reply' and 'resolve' is a top-level verdict/effect and carries no
      -- path/line; 'resolve' keeps the thread's anchor there and holds the
      -- thread's GraphQL node id in body, because it posts no prose. It
      -- replaced the old 'approve' 0/1 column, whose 1s migrated to
      -- action='approve'.
      action TEXT NOT NULL DEFAULT 'comment',
      -- 'resolve' and 'reply': the review comment the thread opened with,
      -- snapshotted when the row was queued. GitHub is the only other place it
      -- lives and an approval card cannot go and fetch it, so without this the
      -- user is asked to approve resolving — or answering — a thread they can
      -- only see the node id of.
      quote TEXT,
      -- 'reply' only: the review thread being answered (a GraphQL node id, the
      -- one the pr tool's threads action prints and resolve names). Its own
      -- column because a reply carries BOTH prose and a thread, and body is
      -- the prose.
      thread_id TEXT,
      status TEXT NOT NULL DEFAULT 'pending',
      fire_at INTEGER,
      comment_url TEXT,
      error TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );
    CREATE INDEX IF NOT EXISTS idx_pr_comment_feed
      ON pr_comment(created_at DESC);

    -- Jira update queue. The task page's "Update Jira" asks the jira_update
    -- one-shot what the ticket should now say — a progress comment, a rewritten
    -- description, a better title — and each proposal parks here 'pending'
    -- with a fire_at: the slack_sent / pr_comment review buffer a third time
    -- (lib/jira_update_queue). Approve (do it now), cancel, or the per-minute
    -- jira-update-queue-sweep cron does it. context_hash is the sha256 of the
    -- task context the proposal was made from, so a second click on an
    -- unchanged session proposes nothing (for an agent-queued row it is the
    -- hash of kind+target+body, same anti-double-post property).
    -- kind: title | description | comment | parent | create. A parent body is
    -- the epic key; a create body is summary-then-description and its
    -- jira_key is the EPIC it is filed under, not an issue that exists yet.
    -- status: pending | sent | cancelled | failed.
    CREATE TABLE IF NOT EXISTS jira_update (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      jira_key TEXT NOT NULL,
      kind TEXT NOT NULL,
      body TEXT NOT NULL,
      context_hash TEXT NOT NULL,
      status TEXT NOT NULL DEFAULT 'pending',
      fire_at INTEGER,
      error TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );
    CREATE INDEX IF NOT EXISTS idx_jira_update_task
      ON jira_update(task_id, status);

    -- Action items: what StackBoard proposes the user should do next, from a
    -- meeting (the copilot at call end), a Slack thread (the slack_actions
    -- one-shot on discovery) or any session (the propose_action_items MCP tool).
    -- A row sits 'pending' until the user resolves it — nothing is created
    -- unasked. status: pending | accepted (StackBoard did it) | done (the user
    -- did it by hand) | dismissed. kind decides what ACCEPT does
    -- (lib/action_items): task → a board task, started on repo_id when set;
    -- review_pr → the read-only PR reviewer on pr_url; reply → detail into the
    -- Slack send queue (source_ref = the slack_activity row); other → a tick.
    -- (source, source_ref) is the dedup key: a source is proposed over ONCE —
    -- and so is a pr_url, across every source (two threads, one PR).
    -- A SLACK ref is '<slack_activity id>:<message ts>': the ask belongs to the
    -- one message that makes it, not to the thread, which is what lets the
    -- Slack page hang its "Open action item" button on that message
    -- (lib/action_items slackConvId; rows written before this are a bare id).
    CREATE TABLE IF NOT EXISTS action_item (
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
    CREATE INDEX IF NOT EXISTS idx_action_item_source
      ON action_item(source, source_ref);

    -- The OTHER sources that asked for the same thing. The pr_url gate above
    -- drops a second proposal rather than writing a duplicate row — but the
    -- thread it dropped is a real thread, and the Slack page's "Open action
    -- item" button reads (source, source_ref), so a deduped conversation lost
    -- its way to the item it had just been folded into. The link is written
    -- INSTEAD of the dropped row; the item's own (source, source_ref) stays on
    -- the row, so this table holds only the extras.
    -- Keyed on the ITEM too: one source folds into as many items as it asked
    -- for (a session proposes over and over; a thread naming two already-known
    -- PRs joins both). Keying on (source, source_ref) alone silently dropped
    -- every link after a source's first.
    CREATE TABLE IF NOT EXISTS action_item_link (
      item_id INTEGER NOT NULL REFERENCES action_item(id) ON DELETE CASCADE,
      source TEXT NOT NULL,
      source_ref TEXT NOT NULL,
      PRIMARY KEY (item_id, source, source_ref)
    );
    CREATE INDEX IF NOT EXISTS idx_action_item_link_source
      ON action_item_link(source, source_ref);

    -- The groomer's last answer: what to work on next, in order (lib/priority).
    -- ref is kind:id -- task:12, action_item:5 -- rather than a real foreign
    -- key, because the queue ranks two different tables against each other and
    -- the row it points at may be gone by the next read. That is fine:
    -- listPriority joins FROM the live candidates, so a rank with no candidate
    -- behind it simply never renders, and the next pass deletes it. The whole
    -- table is rewritten per pass; a pass that fails leaves the last one
    -- standing.
    CREATE TABLE IF NOT EXISTS priority_rank (
      ref TEXT PRIMARY KEY,
      rank INTEGER NOT NULL,
      reason TEXT NOT NULL DEFAULT '',
      ranked_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- Rows the user sent to the BOTTOM of the queue: "not now, but do not lose
    -- it" (lib/priority setPriorityDeferred). The same ref vocabulary as
    -- priority_rank and the same tolerance for a ref whose row has gone --
    -- listPriority joins FROM the live candidates, so a stale deferral never
    -- renders. Its own table because the groomer REWRITES priority_rank whole
    -- every pass, and the user's "later" has to outlive that.
    -- until NULL = "later", for an hour from at (lib/priority laterFor).
    -- until set = DISMISSED rather than deferred: off the list entirely
    -- until that moment, then back on its own. The two are one table because
    -- they are one move with two strengths, and a ref is only ever in one of
    -- them (lib/priority setPriorityDeferred).
    CREATE TABLE IF NOT EXISTS priority_defer (
      ref TEXT PRIMARY KEY,
      at INTEGER NOT NULL DEFAULT (unixepoch()),
      until INTEGER
    );

    -- What the queue served last, so the next read can tell which rows LEFT
    -- it: the page's "Recently processed" (lib/priority noteProcessed). row =
    -- the slim JSON the wire shows for a processed row; gone_at (epoch MS) NULL
    -- while the row is still on the list, set the read it disappears, cleared if
    -- it comes back. Only the newest few gone rows are kept. In the DB, not memory,
    -- because each route bundle gets its own copy of a module-level variable.
    CREATE TABLE IF NOT EXISTS priority_seen (
      ref TEXT PRIMARY KEY,
      row TEXT NOT NULL,
      gone_at INTEGER
    );

    -- The Gmail feed behind the /emails page (lib/gmail). One row per Gmail
    -- THREAD matched by settings.gmail.query, keyed by Gmail's thread id so a
    -- re-fetch never duplicates; history_id is Gmail's change counter for the
    -- thread, so an unchanged thread costs no threads.get. created_at is the
    -- NEWEST message's moment (seconds), exactly as slack_activity's is, so the
    -- feed orders and pages the same way. read_at NULL = unread in the feed —
    -- local state, mirrored FROM Gmail's UNREAD label on fetch and never written
    -- back (the token is gmail.readonly). messages is a JSON GmailMessage[]
    -- (lib/gmail_mime). proposed_ts is the action-item proposer's watermark,
    -- as slack_activity.proposed_ts is.
    CREATE TABLE IF NOT EXISTS gmail_thread (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      thread_id TEXT NOT NULL UNIQUE,
      history_id TEXT,
      subject TEXT NOT NULL DEFAULT '',
      snippet TEXT NOT NULL DEFAULT '',
      link TEXT NOT NULL DEFAULT '',
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      fetched_at INTEGER NOT NULL DEFAULT (unixepoch()),
      read_at INTEGER,
      messages TEXT NOT NULL DEFAULT '[]',
      proposed_ts TEXT
    );
    CREATE INDEX IF NOT EXISTS idx_gmail_thread_feed
      ON gmail_thread(created_at DESC, id DESC);

    -- The outbound half of the Email feed (lib/gmail_queue) — the slack_sent
    -- table's twin, and the review buffer a fourth time. EVERY reply StackBoard
    -- sends is a row here first: an agent's email_post, and the user's own
    -- composer, which queues and then approves in the same click. status:
    -- pending | sent | cancelled | failed, with a fire_at only when
    -- settings.gmail.send_on_timeout lets a row leave on its own (the default
    -- 'hold' means never — a null fire_at is what the sweep skips and the UI
    -- reads as "awaiting approval"). thread_id is Gmail's, so a send needs no
    -- join; thread_row_id is the local row, for the link back to the feed.
    -- in_reply_to is the answered message's RFC Message-Id, null when the stored
    -- message predates keeping it (the threadId still threads the reply).
    CREATE TABLE IF NOT EXISTS gmail_sent (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER REFERENCES task(id) ON DELETE SET NULL,
      thread_row_id INTEGER,
      thread_id TEXT NOT NULL,
      in_reply_to TEXT,
      to_addr TEXT NOT NULL,
      subject TEXT NOT NULL DEFAULT '',
      text TEXT NOT NULL,
      link TEXT NOT NULL DEFAULT '',
      sent_message_id TEXT,
      status TEXT NOT NULL DEFAULT 'pending',
      fire_at INTEGER,
      error TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );
    CREATE INDEX IF NOT EXISTS idx_gmail_sent_feed
      ON gmail_sent(created_at DESC, id DESC);

    -- Scheduled messages. The user stages a (task, message) to send NOT now but
    -- at fire_at — a preset ("next session refresh" = the next Claude usage-
    -- window reset, "in 1 hour") or a custom time. The cron builtin
    -- scheduled-sweep delivers due rows via the Auto Start wake path (resume the
    -- session if needed + enqueue into the message queue). status: pending |
    -- sent | failed | cancelled. Cascades when the task is deleted.
    CREATE TABLE IF NOT EXISTS scheduled_message (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      message TEXT NOT NULL,
      fire_at INTEGER NOT NULL,
      status TEXT NOT NULL DEFAULT 'pending',
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      sent_at INTEGER,
      error TEXT
    );

    -- Cron jobs — the scheduler behind the Cron page. Two flavors:
    -- 'builtin' (code-defined, e.g. GitHub PR/CI fetch — the registry in
    -- lib/cron.ts supplies the run fn, keyed by 'key') and 'command' (a
    -- user-defined shell command). The last TWO runs are kept: on each run start
    -- the last_* columns shift into prev_* and last_* is cleared then refilled —
    -- so the detail pane can still show a log (the previous run) while the latest
    -- run is mid-flight. No deeper run-history table accumulates. enabled 0/1;
    -- *_status is running | success | failed | NULL (never run).
    CREATE TABLE IF NOT EXISTS cron_job (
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
      last_log TEXT,
      prev_status TEXT,
      prev_started_at INTEGER,
      prev_ended_at INTEGER,
      prev_exit_code INTEGER,
      prev_log TEXT
    );

    -- Cron run history. One row per run (newest = highest id). Supersedes the
    -- 2-run last_*/prev_* columns on cron_job for the detail pane: how many to
    -- retain + show per job is settings.cron.keep_runs, pruned on each run
    -- start. cron_job keeps a denormalized last_status/last_started_at summary
    -- (cheap reads for the scheduler throttle + the job list); the full logs
    -- live here. ON DELETE CASCADE clears a custom job's runs when it's deleted.
    CREATE TABLE IF NOT EXISTS cron_run (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      job_id INTEGER NOT NULL REFERENCES cron_job(id) ON DELETE CASCADE,
      status TEXT,
      started_at INTEGER NOT NULL DEFAULT (unixepoch()),
      ended_at INTEGER,
      exit_code INTEGER,
      log TEXT NOT NULL DEFAULT ''
    );

    -- Flow trigger state — the cursors the two POLLED flow triggers keep
    -- (lib/flow_state.ts). Two key shapes, one table because both are the same
    -- fact ("where did this trigger get to"): ` + "`" + `slack:<channel>` + "`" + ` is the watch
    -- cursor (the newest Slack ts already offered to the slack.message flows on
    -- that channel) and ` + "`" + `schedule:<flow id>` + "`" + ` is the last time a schedule.fired
    -- flow ran. Not settings: these are written every sweep, and settings.flows
    -- is the user's edited document.
    CREATE TABLE IF NOT EXISTS flow_trigger_state (
      key TEXT PRIMARY KEY,
      value TEXT NOT NULL
    );

    -- FCM device tokens, one row per install of the native client (M3-F9, D7).
    -- The device push channel: a native app is reached through Firebase when it
    -- is closed. The token is a capability to push to that device, so no route
    -- ever returns it whole — only its tail. Keyed by the token itself (FCM's
    -- own identity for an install) and pruned when FCM answers that it is dead.
    CREATE TABLE IF NOT EXISTS fcm_device (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      token TEXT NOT NULL UNIQUE,
      -- 'ios' | 'android' | 'macos' | 'windows' — what the client says it is.
      platform TEXT NOT NULL DEFAULT 'unknown',
      -- Human label for the devices list, e.g. "My iPhone". Client-supplied.
      label TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- Tool-call audit log. The PreToolUse:Bash hook records every shell command a
    -- task session runs here, so a rogue system change (the motivating case: a
    -- session ran 'xattr -d com.apple.quarantine') is visible after the fact in
    -- the toolbox Tool-calls view. task_id is a plain int, NOT a cascade FK —
    -- the audit trail must survive the task being deleted. Retention is 30 days
    -- with a row-count backstop, enforced by LAZY pruning in lib/tool_calls (no
    -- cron — deletes piggyback on inserts + reads), like the hooks.jsonl rotation.
    CREATE TABLE IF NOT EXISTS tool_call (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      task_id INTEGER,
      run_id INTEGER,
      session TEXT,
      cwd TEXT,
      tool TEXT NOT NULL,
      command TEXT
    );

    -- Manager runs: one row per Manager the pool spawns (lib/manager_run_log),
    -- from spawn to exit — the durable record the in-memory pool never kept.
    -- claude_session_id is stamped by its first hook and names the transcript
    -- (<id>.jsonl under the Manager project dir, lib/manager_runs); task_id /
    -- notification_id are the last ones it was fed. Capped at 500 rows, pruned
    -- on insert, a pruned row's transcript deleted with it.
    CREATE TABLE IF NOT EXISTS manager_run (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      claude_session_id TEXT,
      launcher TEXT,
      started_at INTEGER NOT NULL DEFAULT (unixepoch()),
      ended_at INTEGER,
      status TEXT NOT NULL DEFAULT 'running',  -- 'running' | 'completed' | 'failed' | 'killed'
      task_id INTEGER,
      notification_id INTEGER
    );

    -- One-shot agent calls (the Judge, slack_suggest/title/link/actions, the
    -- research synthesisers): a flow step rendering a prompt, calling the LLM
    -- once and parsing the declared outputs. Nothing used to remember these —
    -- the verdict landed on task.judge_last_* and the call itself was gone — so
    -- the Agents page's Runs tab had nothing to show for them. One row per call
    -- (a cache hit included: it is still the agent answering), written by
    -- lib/oneshot_agent, bounded by a row cap pruned lazily like tool_call.
    CREATE TABLE IF NOT EXISTS oneshot_run (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      agent_id TEXT NOT NULL,
      flow_id TEXT,                              -- the flow whose step made the call
      task_id INTEGER,                           -- the task in context, if any
      started_at INTEGER NOT NULL DEFAULT (unixepoch()),
      duration_ms INTEGER NOT NULL,
      ok INTEGER NOT NULL,
      cached INTEGER NOT NULL DEFAULT 0,
      reason TEXT,                               -- why it failed
      outputs TEXT,                              -- JSON of the declared outputs
      launcher TEXT,
      model TEXT
    );

    -- What one Claude transcript spent, for the Costs page (lib/claude_cost).
    -- One row per ~/.claude/projects/<encoded-cwd>/<session id>.jsonl, which
    -- is the authoritative local record of a session's billed usage — far more
    -- so than anything the terminal could be scraped for. Keyed by the session
    -- id because that is what an agent_run / aux_session / manager_run row
    -- carries; cwd is the fallback owner lookup for a session whose row is
    -- gone (a /clear leg, a GC'd run).
    --
    -- A CACHE of what is on disk, never a source: dropping the table costs one
    -- rescan. scanned_bytes + last_request_id make that rescan incremental
    -- AND exact - see lib/claude_cost for why the second one is needed.
    -- Deliberately TOKENS only: dollars are derived on read, so a price change
    -- re-prices history instead of invalidating it.
    CREATE TABLE IF NOT EXISTS session_cost (
      claude_session_id TEXT PRIMARY KEY,
      path TEXT NOT NULL,
      cwd TEXT,
      scanned_bytes INTEGER NOT NULL DEFAULT 0,
      last_request_id TEXT,
      started_at INTEGER,
      ended_at INTEGER,
      by_day TEXT NOT NULL DEFAULT '{}',   -- { day: { model: Tokens } }
      updated_at INTEGER NOT NULL DEFAULT (unixepoch())
    );
    CREATE INDEX IF NOT EXISTS idx_session_cost_cwd ON session_cost(cwd);

    -- Background tasks a session started (Claude Code's run_in_background bash,
    -- plus anything else the Stop hook's background_tasks list carries:
    -- subagents, MCP monitors). Two writers, both in the agent-hooks route:
    -- PostToolUse:Bash inserts the row the moment one starts (so a long build is
    -- visible mid-turn), and Stop RECONCILES against the live list — a row the
    -- list no longer carries has finished. output_path is Claude Code's own
    -- <id>.output file, resolved once at insert time (lib/background_tasks),
    -- and is null for a kind that writes no log.
    CREATE TABLE IF NOT EXISTS background_task (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      bg_id TEXT NOT NULL,
      type TEXT,
      status TEXT NOT NULL DEFAULT 'running',
      command TEXT,
      description TEXT,
      output_path TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      updated_at INTEGER NOT NULL DEFAULT (unixepoch()),
      UNIQUE(task_id, bg_id)
    );

    -- Subagents a session spawned (lib/subagents.ts), from the SubagentStart /
    -- SubagentStop hooks. transcript_path is Claude Code's agent-<id>.jsonl.
    CREATE TABLE IF NOT EXISTS subagent (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      agent_id TEXT NOT NULL,
      agent_type TEXT,
      status TEXT NOT NULL DEFAULT 'running',
      transcript_path TEXT,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      updated_at INTEGER NOT NULL DEFAULT (unixepoch()),
      UNIQUE(task_id, agent_id)
    );

    CREATE INDEX IF NOT EXISTS idx_task_column ON task(column_id);
    CREATE INDEX IF NOT EXISTS idx_workspace_task ON workspace(task_id);
    CREATE INDEX IF NOT EXISTS idx_task_pr_task ON task_pr(task_id);
    CREATE INDEX IF NOT EXISTS idx_task_pr_url ON task_pr(url);
    CREATE INDEX IF NOT EXISTS idx_task_tracking_pr_task ON task_tracking_pr(task_id);
    CREATE INDEX IF NOT EXISTS idx_task_tracking_pr_url ON task_tracking_pr(url);
    CREATE INDEX IF NOT EXISTS idx_task_workflow_run_task ON task_workflow_run(task_id);
    CREATE INDEX IF NOT EXISTS idx_task_document_task ON task_document(task_id);
    -- latestRunForTask / lastActivity hot path: WHERE task_id = ? ORDER BY id
    -- DESC LIMIT 1 (every task-detail render). Index entries sort by rowid
    -- within each task_id, so this serves both the filter and the ordering —
    -- the other child-of-task tables already carry the matching task_id index.
    CREATE INDEX IF NOT EXISTS idx_background_task_task ON background_task(task_id);
    CREATE INDEX IF NOT EXISTS idx_agent_run_task ON agent_run(task_id);
    CREATE INDEX IF NOT EXISTS idx_user_prompt_created ON user_prompt(created_at);
    CREATE INDEX IF NOT EXISTS idx_injected_prompt_created ON injected_prompt(created_at);
    CREATE INDEX IF NOT EXISTS idx_manager_decision_task ON manager_decision(task_id);
    -- Stats / dashboard hot path: range scans on time columns.
    CREATE INDEX IF NOT EXISTS idx_task_pr_created_at ON task_pr(created_at);
    CREATE INDEX IF NOT EXISTS idx_task_workflow_run_created_at ON task_workflow_run(created_at);
    CREATE INDEX IF NOT EXISTS idx_agent_run_started_at ON agent_run(started_at);
    -- Notification hub: newest-first list + unread count.
    CREATE INDEX IF NOT EXISTS idx_notification_created ON notification(created_at);
    CREATE INDEX IF NOT EXISTS idx_notification_unread ON notification(read_at);
    -- scheduled-sweep hot path: pending rows whose fire_at has passed.
    CREATE INDEX IF NOT EXISTS idx_scheduled_message_status_fire ON scheduled_message(status, fire_at);
    -- Cron detail/prune hot path: newest runs for a job (job_id filter + id DESC).
    CREATE INDEX IF NOT EXISTS idx_cron_run_job ON cron_run(job_id, id DESC);
  `

// taskDependencySQL is lib/db.ts:990.
const taskDependencySQL = `
    CREATE TABLE IF NOT EXISTS task_dependency (
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      depends_on_task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      created_at INTEGER NOT NULL DEFAULT (unixepoch()),
      PRIMARY KEY (task_id, depends_on_task_id)
    );
    CREATE INDEX IF NOT EXISTS idx_task_dependency_depends_on
      ON task_dependency (depends_on_task_id);
  `

// orchestratorEventSQL is lib/db.ts:1010.
const orchestratorEventSQL = `
    CREATE TABLE IF NOT EXISTS orchestrator_event (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      project_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      task_id INTEGER NOT NULL REFERENCES task(id) ON DELETE CASCADE,
      at INTEGER NOT NULL DEFAULT (unixepoch()),
      kind TEXT NOT NULL,
      summary TEXT NOT NULL DEFAULT '',
      data TEXT
    );
    CREATE INDEX IF NOT EXISTS idx_orchestrator_event_project
      ON orchestrator_event (project_id, id);
  `

// backfillFirstInProgressSQL is lib/db.ts:1089.
const backfillFirstInProgressSQL = `UPDATE task SET first_in_progress_at = created_at
        WHERE first_in_progress_at IS NULL AND column_id != 'backlog'`

// backfillDoneAtSQL is lib/db.ts:1109.
const backfillDoneAtSQL = `UPDATE task SET done_at = COALESCE(
          (SELECT MAX(r.ended_at) FROM agent_run r
            WHERE r.task_id = task.id AND r.ended_at IS NOT NULL),
          (SELECT MAX(p.created_at) FROM task_pr p WHERE p.task_id = task.id),
          created_at)
        WHERE done_at IS NULL AND column_id = 'done'`

// migrateReviewPrURLSQL is lib/db.ts:1287.
const migrateReviewPrURLSQL = `INSERT OR IGNORE INTO task_tracking_pr (task_id, url)
         SELECT id, review_pr_url FROM task
          WHERE review_pr_url IS NOT NULL AND TRIM(review_pr_url) != ''`

// backfillSlackPermalinkSQL is lib/db.ts:1334.
const backfillSlackPermalinkSQL = `UPDATE task
          SET slack_permalink = (
            SELECT sa.permalink FROM slack_activity sa
             WHERE sa.jira_key = task.jira_key
               AND sa.permalink IS NOT NULL
             LIMIT 1
          )
        WHERE slack_permalink IS NULL
          AND jira_key IN (
            SELECT jira_key FROM slack_activity
             WHERE jira_key IS NOT NULL AND permalink IS NOT NULL
          )`

// moveSlackActivityScheduleSQL is lib/db.ts:1355.
const moveSlackActivityScheduleSQL = `UPDATE cron_job SET schedule = '* * * * *'
        WHERE key = 'builtin:slack-activity' AND schedule = '*/15 * * * *'`

// rebuildTaskSQL is lib/db.ts:1365.
const rebuildTaskSQL = `
        BEGIN;
        CREATE TABLE task__new (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          title TEXT NOT NULL,
          description TEXT NOT NULL DEFAULT '',
          column_id TEXT NOT NULL DEFAULT 'backlog',
          jira_key TEXT NOT NULL UNIQUE,
          created_at INTEGER NOT NULL DEFAULT (unixepoch()),
          updated_at INTEGER NOT NULL DEFAULT (unixepoch()),
          jira_assignee_account_id TEXT,
          jira_assignee_name TEXT,
          jira_assignee_email TEXT,
          claude_session_id TEXT
        );
        INSERT INTO task__new
          (id, title, description, column_id, jira_key, created_at, updated_at,
           jira_assignee_account_id, jira_assignee_name, jira_assignee_email, claude_session_id)
        SELECT id, title, description, column_id, jira_key, created_at, updated_at,
               jira_assignee_account_id, jira_assignee_name, jira_assignee_email, claude_session_id
        FROM task;
        DROP TABLE task;
        ALTER TABLE task__new RENAME TO task;
        COMMIT;
      `

// backfillLastActivitySQL is lib/db.ts:1434.
const backfillLastActivitySQL = `UPDATE agent_run SET last_activity_at = COALESCE(ended_at, started_at)
       WHERE last_activity_at IS NULL`

// rebuildRepoSQL is lib/db.ts:1600.
const rebuildRepoSQL = `
        BEGIN;
        CREATE TABLE repo__new (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          name TEXT NOT NULL,
          path TEXT NOT NULL,
          default_base TEXT NOT NULL DEFAULT 'main',
          remote_url TEXT,
          created_at INTEGER NOT NULL DEFAULT (unixepoch()),
          color TEXT,
          ssh_host TEXT
        );
        INSERT INTO repo__new (id, name, path, default_base, remote_url, created_at, color, ssh_host)
          SELECT id, name, path, default_base, remote_url, created_at, color, ssh_host FROM repo;
        DROP TABLE repo;
        ALTER TABLE repo__new RENAME TO repo;
        CREATE UNIQUE INDEX idx_repo_host_path ON repo(COALESCE(ssh_host, ''), path);
        COMMIT;
      `

// rebuildNotificationSQL is lib/db.ts:1647.
const rebuildNotificationSQL = `
        BEGIN;
        DROP INDEX IF EXISTS idx_notification_created;
        DROP INDEX IF EXISTS idx_notification_unread;
        ALTER TABLE notification RENAME TO notification__old;
        CREATE TABLE notification (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          task_id INTEGER REFERENCES task(id) ON DELETE CASCADE,
          run_id INTEGER,
          type TEXT NOT NULL,
          title TEXT NOT NULL,
          created_at INTEGER NOT NULL DEFAULT (unixepoch()),
          read_at INTEGER
        );
        INSERT INTO notification (id, task_id, run_id, type, title, created_at, read_at)
          SELECT id, task_id, run_id, type, title, created_at, read_at FROM notification__old;
        DROP TABLE notification__old;
        CREATE INDEX IF NOT EXISTS idx_notification_created ON notification(created_at);
        CREATE INDEX IF NOT EXISTS idx_notification_unread ON notification(read_at);
        COMMIT;
      `

// prAskReviewSQL is lib/db.ts:1700.
const prAskReviewSQL = `
    CREATE TABLE IF NOT EXISTS pr_ask_review (
      url TEXT PRIMARY KEY,
      slack_url TEXT,
      channel TEXT,
      ts TEXT,
      channel_id TEXT,
      asked_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- Every reviewer the USER has put on a PR, by repo. The learning half of
    -- the reviewer suggestions (lib/reviewers.ts): who you asked last time is
    -- the best predictor of who you will ask this time, and it is the only
    -- one of the four signals that is not already recorded somewhere else.
    -- One row per add, not per person — the COUNT is the signal, and a repeat
    -- is exactly the evidence that matters.
    -- The workspace's Slack directory, as users.info answered it.
    --
    -- A DURABLE cache for what was a process-local Map: users.info is paced at
    -- 100 calls a minute, so resolving the ~130 people a board has seen costs a
    -- MINUTE, and before this it was paid again after every restart. The People
    -- page (lib/people.ts) is what made that visible — it needs a name for every
    -- teammate at once — but the Slack feed pays the same toll on every cold
    -- start.
    --
    -- is_bot is here because it is the only reliable way to tell an app from a
    -- colleague: a bot user IS a user and gets a U… id exactly as a person
    -- does, so no id test and no name blocklist can do it.
    --
    -- fetched_at ages a row out (a display name or avatar does change, just
    -- not often). A read that cannot reach the table falls through to the live
    -- call, so this is a cache and never a source of truth.
    CREATE TABLE IF NOT EXISTS slack_user (
      id TEXT PRIMARY KEY,
      name TEXT,
      avatar TEXT,
      email TEXT,
      is_bot INTEGER,
      fetched_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    -- What each person is working on, as lib/people_summary last wrote it:
    -- a model's reading of the rows the board already holds about them. One
    -- row per Person.id. items is JSON, each item carrying the records it
    -- cites, so the page shows its receipts without re-deriving anything.
    -- input_hash is what the summary was written FROM — a pass whose input
    -- hashes the same makes no call. A row with no items is a bookmark: asked,
    -- nothing citable came back.
    CREATE TABLE IF NOT EXISTS person_summary (
      person_id TEXT PRIMARY KEY,
      tier TEXT NOT NULL,
      headline TEXT NOT NULL DEFAULT '',
      items TEXT NOT NULL DEFAULT '[]',
      sources TEXT NOT NULL DEFAULT '[]',
      input_hash TEXT NOT NULL,
      generated_at INTEGER NOT NULL DEFAULT (unixepoch())
    );

    CREATE TABLE IF NOT EXISTS reviewer_tag (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      -- "owner/repo", lowercased: the suggestion is a per-repo habit.
      repo TEXT NOT NULL,
      -- A GitHub login, or "org/team".
      login TEXT NOT NULL,
      tagged_at INTEGER NOT NULL DEFAULT (unixepoch())
    );
    CREATE INDEX IF NOT EXISTS idx_reviewer_tag_repo ON reviewer_tag(repo, tagged_at DESC);
  `

// migrateAskReviewSQL is lib/db.ts:1773.
const migrateAskReviewSQL = `
      INSERT OR IGNORE INTO pr_ask_review
        (url, slack_url, channel, ts, channel_id, asked_at)
      SELECT url, ask_review_slack_url, ask_review_channel,
             ask_review_ts, ask_review_channel_id, ask_review_at
        FROM task_pr p
       WHERE ask_review_at IS NOT NULL
         AND ask_review_at = (
           SELECT MAX(p2.ask_review_at) FROM task_pr p2 WHERE p2.url = p.url
         );
    `

// dropDeadTablesSQL is lib/db.ts:1804.
const dropDeadTablesSQL = `
    DROP TABLE IF EXISTS agent_event;
    DROP TABLE IF EXISTS feedback;
  `

// injectedPromptUnconsumedSQL is lib/db.ts:1952.
const injectedPromptUnconsumedSQL = `CREATE INDEX IF NOT EXISTS idx_injected_prompt_unconsumed
       ON injected_prompt(task_id, created_at) WHERE consumed_at IS NULL`

// noteSQL is lib/db.ts:2015.
const noteSQL = `
    CREATE TABLE IF NOT EXISTS note (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      title TEXT NOT NULL DEFAULT '',
      body TEXT NOT NULL DEFAULT '',
      strokes TEXT NOT NULL DEFAULT '[]',
      created_at INTEGER NOT NULL,
      updated_at INTEGER NOT NULL
    );
  `

// reviewFileSQL is lib/db.ts:2029.
const reviewFileSQL = `
    CREATE TABLE IF NOT EXISTS review_file (
      id INTEGER PRIMARY KEY AUTOINCREMENT,
      path TEXT NOT NULL UNIQUE,
      title TEXT NOT NULL DEFAULT '',
      note TEXT NOT NULL DEFAULT '',
      task_id INTEGER,
      created_at INTEGER NOT NULL
    );
  `

// alertEpisodeSQL is lib/db.ts:2045.
const alertEpisodeSQL = `
    CREATE TABLE IF NOT EXISTS alert_episode (
      source TEXT NOT NULL,
      alert_id TEXT NOT NULL,
      started_at INTEGER NOT NULL,
      alert TEXT NOT NULL,
      ended_at INTEGER,
      PRIMARY KEY (source, alert_id, started_at)
    );
    CREATE INDEX IF NOT EXISTS idx_alert_episode_ended ON alert_episode(ended_at);
  `
