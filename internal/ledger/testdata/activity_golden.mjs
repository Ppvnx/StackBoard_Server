// Regenerates activity_golden.json from the TypeScript host's lib/process_activity.mjs — the oracle
// the Go port is checked against. Usage: node activity_golden.mjs <path to the TS checkout> > activity_golden.json
import path from "node:path";
import { pathToFileURL } from "node:url";

const ts = process.argv[2];
const { buildActivity, parsePs } = await import(pathToFileURL(path.join(ts, "lib/process_activity.mjs")).href);

const PS = [
  "  PID  PPID   RSS      TIME COMMAND",
  "    1     0  31600   1:08.66 /sbin/launchd",
  "  100     1  40000   0:10.00 /opt/sb/bin/StackBoard Server /opt/sb/scripts/serve-with-log.mjs",
  "  101   100 500000   2:00.00 /opt/sb/bin/StackBoard Server /opt/sb/node_modules/.bin/next start",
  "  200     1  30000   0:05.00 /opt/sb/bin/StackBoard Server /opt/sb/scripts/pty-daemon.mjs",
  "  201   200 410000  16:30.00 /Users/me/.sb/bin/StackBoard Sessions --session-id abc",
  "  102   101 180000   0:20.00 /Users/me/.sb/bin/StackBoard Sessions --settings /x/chat-hooks-settings.json",
  "  202   201  60000   0:01.00 node /Users/me/mcp/server.mjs",
  "  203   201   1000   1-02:03:04 C:\\tools\\helper.exe --flag",
  "  204   201   1000   - zombie",
  "  300     1 507696  11:00.00 /Applications/StackBoard.app/Contents/MacOS/StackBoard",
  "  900     1  12000   0:30.00 /usr/libexec/logd",
  "  901   900   4000   0:00.10 claude",
].join("\n");
// The same board a moment later: CPU time moved, one process is new.
const PS2 = PS.replace("2:00.00", "2:01.50").replace("16:30.00", "16:30.75").replace("0:01.00", "0:01.01") +
  "\n  205   201   2000   0:00.20 git status";
// The desktop client started the host, so the host hangs under it instead of being a root.
const PS3 = PS.replace("  100     1  40000", "  100   300  40000");

const PROCESSES = {
  hosts: [{ kind: "host", pid: 100, worker_pid: 101, port: 8442, mode: "prod", root: "/opt/sb", started_at: 10, self: true }],
  pty_daemons: [{
    kind: "pty_daemon", pid: 200, sock: "/sock", started_at: 20, connected: true,
    sessions: [{ key: 7, pid: 201, task_id: 42, cwd: "/w", started_at: 30 }],
  }],
};
const NONE = { hosts: [], pty_daemons: [] };

const cases = [
  { name: "base", ps: PS, processes: PROCESSES, local: [], selfPid: 0, now: 1000, previous: null },
  { name: "local", ps: PS, processes: PROCESSES, local: [{ pid: 102, label: "Claude Code 1", task_id: null, started_at: 40 }], selfPid: 0, now: 1000, previous: null },
  { name: "delta", ps: PS2, processes: PROCESSES, local: [], selfPid: 0, now: 3000, previous: { ps: PS, now: 1000 } },
  { name: "self-untagged", ps: PS, processes: NONE, local: [], selfPid: 900, now: 1000, previous: null },
  { name: "client-parent", ps: PS3, processes: PROCESSES, local: [], selfPid: 101, now: 1000, previous: null },
];
for (const c of cases) {
  const previous = c.previous
    ? buildActivity({ psRows: parsePs(c.previous.ps), processes: c.processes, now: c.previous.now }).sample
    : null;
  const { rows, window_ms } = buildActivity({
    psRows: parsePs(c.ps), processes: c.processes, local: c.local, previous, selfPid: c.selfPid, now: c.now,
  });
  c.out = { rows, window_ms };
}
process.stdout.write(JSON.stringify(cases, null, 1) + "\n");
