/**
 * The Activity Monitor's pure half (`lib/process_activity.mjs`): parsing `ps`,
 * deciding which trees are StackBoard's, and turning cumulative CPU time into a
 * rate. No host, no `ps` — the scan's text comes in as a string.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { buildActivity, cpuMsOf, parsePs, processName } from "../lib/process_activity.mjs";

/** `ps -ww -eo pid=,ppid=,rss=,time=,command=` over a board that is running:
 *  a supervisor with its worker, a daemon with one session under it, the
 *  desktop client, and two processes that are nobody's business of ours. */
const PS = [
  "    1     0  31600   1:08.66 /sbin/launchd",
  "  100     1  40000   0:10.00 /opt/sb/bin/StackBoard Server /opt/sb/scripts/serve-with-log.mjs",
  "  101   100 500000   2:00.00 /opt/sb/bin/StackBoard Server /opt/sb/node_modules/.bin/next start",
  "  200     1  30000   0:05.00 /opt/sb/bin/StackBoard Server /opt/sb/scripts/pty-daemon.mjs",
  "  201   200 410000  16:30.00 /Users/me/.sb/bin/StackBoard Sessions --session-id abc",
  "  102   101 180000   0:20.00 /Users/me/.sb/bin/StackBoard Sessions --settings /x/chat-hooks-settings.json",
  "  202   201  60000   0:01.00 node /Users/me/mcp/server.mjs",
  "  300     1 507696  11:00.00 /Applications/StackBoard.app/Contents/MacOS/StackBoard",
  "  900     1  12000   0:30.00 /usr/libexec/logd",
  "  901   900   4000   0:00.10 claude",
].join("\n");

const PROCESSES = {
  hosts: [
    { kind: "host", pid: 100, worker_pid: 101, port: 8442, mode: "prod", root: "/opt/sb", started_at: 10, self: true },
  ],
  pty_daemons: [
    {
      kind: "pty_daemon",
      pid: 200,
      sock: "/sock",
      started_at: 20,
      connected: true,
      sessions: [{ key: 7, pid: 201, task_id: 42, cwd: "/w", started_at: 30 }],
    },
  ],
};

const build = (over = {}) => buildActivity({ psRows: parsePs(PS), processes: PROCESSES, now: 1_000, ...over });
const byPid = (rows) => new Map(rows.map((r) => [r.pid, r]));

describe("cpuMsOf", () => {
  it("reads BSD's unbounded-minutes form", () => {
    assert.equal(cpuMsOf("  1:08.66"), 68_660);
    assert.equal(cpuMsOf("123:45.00"), 123 * 60_000 + 45_000);
  });

  it("reads the hours and days forms other platforms grow", () => {
    assert.equal(cpuMsOf("2:00:00"), 7_200_000);
    assert.equal(cpuMsOf("1-00:00:00"), 86_400_000);
  });

  it("answers null for anything else, so the line is dropped not guessed", () => {
    assert.equal(cpuMsOf("-"), null);
    assert.equal(cpuMsOf("TIME"), null);
  });
});

describe("processName", () => {
  it("keeps the names lib/process_name.mjs went to the trouble of setting", () => {
    assert.equal(processName("/opt/sb/bin/StackBoard Server /x/next start"), "StackBoard Server");
    assert.equal(processName("/Users/me/.sb/bin/StackBoard Sessions --session-id abc"), "StackBoard Sessions");
  });

  it("is the executable's basename otherwise", () => {
    assert.equal(processName("/usr/libexec/logd"), "logd");
    assert.equal(processName("node /Users/me/mcp/server.mjs"), "node");
    assert.equal(processName("claude"), "claude");
  });
});

describe("buildActivity", () => {
  it("names every row the ledger knows, and calls the rest children", () => {
    const rows = byPid(build().rows);
    assert.equal(rows.get(100).kind, "host");
    assert.equal(rows.get(101).kind, "server");
    assert.equal(rows.get(200).kind, "pty_daemon");
    assert.equal(rows.get(201).kind, "session");
    assert.equal(rows.get(201).task_id, 42);
    assert.equal(rows.get(300).kind, "client");
    assert.equal(rows.get(202).kind, "child", "an MCP server under a session is a child");
  });

  it("lists only StackBoard's own trees", () => {
    const rows = byPid(build().rows);
    assert.equal(rows.has(1), false, "launchd is not ours because it spawned us");
    assert.equal(rows.has(900), false);
    assert.equal(rows.has(901), false, "a `claude` the user started themselves is not a session");
  });

  it("emits a tree: a root at depth 0, then what hangs off it", () => {
    const { rows } = build();
    assert.deepEqual(rows.map((r) => [r.pid, r.depth]), [
      [100, 0], [101, 1], [102, 2],
      [200, 0], [201, 1], [202, 2],
      [300, 0],
    ]);
  });

  it("names the PTYs next-server holds itself, which are in no ledger", () => {
    // A Terminal page chat, a login shell and a Manager die with the host, so
    // nothing registers them; untagged they read as an anonymous child of the
    // server, which is exactly what the page showed.
    const bare = byPid(build().rows).get(102);
    assert.equal(bare.kind, "child");
    assert.equal(bare.label, null);

    const local = [{ pid: 102, label: "Claude Code 1", task_id: null, started_at: 40 }];
    const named = byPid(build({ local }).rows).get(102);
    assert.equal(named.kind, "session");
    assert.equal(named.label, "Claude Code 1");
    assert.equal(named.started_at, 40);
    assert.equal(named.depth, 2, "still under the server that holds it, not a root of its own");
  });

  it("carries the ledger's own facts onto the row", () => {
    const rows = byPid(build().rows);
    assert.equal(rows.get(100).self, true);
    assert.equal(rows.get(200).self, true, "the daemon this host is connected to");
    assert.equal(rows.get(201).started_at, 30);
    assert.equal(rows.get(101).rss, 500_000 * 1024, "RSS leaves here in bytes");
  });

  it("roots the host answering the request even with no ledger row for it", () => {
    const { rows } = build({ processes: { hosts: [], pty_daemons: [] }, selfPid: 101 });
    assert.deepEqual(rows.map((r) => r.pid), [101, 102, 300], "and what it holds comes with it");
    assert.equal(rows[0].kind, "server");
    assert.equal(rows[0].self, true);
  });

  it("has no percentage on the first read, and a rate on the next", () => {
    const first = build();
    assert.equal(first.window_ms, null);
    assert.equal(byPid(first.rows).get(201).cpu, null);

    // Ten seconds later the session has burned five of them: half a core.
    const later = PS.replace("16:30.00 /Users/me/.sb/bin/StackBoard Sessions", "16:35.00 /Users/me/.sb/bin/StackBoard Sessions");
    const second = buildActivity({
      psRows: parsePs(later),
      processes: PROCESSES,
      previous: first.sample,
      now: 11_000,
    });
    assert.equal(second.window_ms, 10_000);
    assert.equal(byPid(second.rows).get(201).cpu, 50);
    assert.equal(byPid(second.rows).get(202).cpu, 0, "idle is 0%, not null");
  });

  it("has no percentage for a pid the previous read never saw", () => {
    const first = buildActivity({ psRows: [], processes: PROCESSES, now: 0 });
    const second = build({ previous: first.sample, now: 5_000 });
    assert.equal(byPid(second.rows).get(201).cpu, null);
  });

  it("answers nothing rather than throwing where there is no `ps`", () => {
    const { rows, window_ms } = buildActivity({ psRows: parsePs(""), processes: PROCESSES });
    assert.deepEqual(rows, []);
    assert.equal(window_ms, null);
  });
});
