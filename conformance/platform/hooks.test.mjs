/**
 * D17 / D20 — both branches of the hook command set, asserted on macOS.
 *
 * Hooks are the ONLY way StackBoard learns a session's state, so this file has
 * two jobs, and the second is the one that matters:
 *
 *   1. the POSIX branch is byte-identical to what is committed (macOS cannot
 *      silently regress — the exact command strings are pinned as literals);
 *   2. the Windows branch actually WORKS. The scripts it names are run for real
 *      against a local stub host, and the POSIX command is run beside them, so
 *      the two are proved to make the same request rather than merely to differ
 *      lexically.
 *
 * No host, no network beyond 127.0.0.1, no sleeps: every wait is a real event
 * (a request arriving, a child exiting).
 */
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import {
  hookCommandFor,
  hookNeedsExecForm,
  resolveHooksConfig,
  rewritesHookCommands,
} from "../../lib/platform/hooks.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const HOOKS_DIR = path.join(REPO_ROOT, "hooks");
const FILES = ["settings.json", "manager-settings.json", "chat-settings.json", "aux-settings.json"];

const read = (file) => JSON.parse(fs.readFileSync(path.join(HOOKS_DIR, file), "utf8"));

/** Every `{type, command}` entry in a config, statusLine included. */
function entriesOf(config) {
  const out = config.statusLine ? [config.statusLine] : [];
  for (const groups of Object.values(config.hooks ?? {})) {
    for (const group of groups) out.push(...(group.hooks ?? []));
  }
  return out;
}

/**
 * The URL a hook reports to — extracted independently of the resolver, so
 * "nothing was lost in translation" isn't asserted against the same regex that
 * did the translating.
 */
const urlOf = (entry) =>
  (entry.command ?? "").match(/"(\$HOOK_BASE_URL[^"]+)"/)?.[1] ??
  (entry.args ?? []).find((a) => a.startsWith("$HOOK_BASE_URL")) ??
  null;

/** The exact POSIX report command on master, rebuilt from its URL. */
const posixReport = (url) =>
  `cat | curl -sS --max-time 10 -X POST -H 'content-type: application/json' ` +
  `--data-binary @- "${url}" >/dev/null 2>&1 || true`;

/** The Bash PreToolUse variant: the reply is RELAYED when it is a deny
 *  (lib/outbound_guard) and swallowed otherwise — the task report and the
 *  non-task guard are the only two hooks whose answer Claude Code must hear. */
const posixGuard = (url) =>
  `cat | curl -sS --max-time 10 -X POST -H 'content-type: application/json' ` +
  `--data-binary @- "${url}" 2>/dev/null | grep -F hookSpecificOutput || true`;
const relaysDeny = (url) => /\/api\/agent-hooks\/PreToolUse\b/.test(url);

/** PreCompact relays a BLOCK (Claude's idle compaction, lib/auto_compact) and
 *  nothing else — its stdout would otherwise become the compaction's instructions. */
const posixBlock = (url) =>
  `cat | curl -sS --max-time 10 -X POST -H 'content-type: application/json' ` +
  `--data-binary @- "${url}" 2>/dev/null | grep -F '"decision":"block"' || true`;
const relaysBlock = (url) => /\/api\/agent-hooks\/PreCompact\b/.test(url);

/** The task Stop re-POSTs while the host refuses the connection (a bounce,
 *  task #466) — test/stop-hook-retry.test.mjs drives both forms of it. */
const posixRetry = (url) =>
  `p=$(cat); n=0; until printf '%s' "$p" | curl -sS --max-time 10 -X POST -H 'content-type: application/json' ` +
  `--data-binary @- "${url}" >/dev/null 2>&1; [ $? -ne 7 ] || [ $n -ge 30 ]; do n=$((n+1)); sleep 1; done; true`;
const retries = (file, url) => file === "settings.json" && /\/api\/agent-hooks\/Stop\?/.test(url);

const POSIX_STATUSLINE = 'bash "$STACKBOARD_HOOKS_DIR/statusline-command.sh"';

describe("hook command selection — the POSIX branch is what is committed", () => {
  it("does not rewrite commands on darwin or linux", () => {
    assert.equal(rewritesHookCommands("darwin"), false);
    assert.equal(rewritesHookCommands("linux"), false);
  });

  it("rewrites them on win32", () => {
    assert.equal(rewritesHookCommands("win32"), true);
  });

  it("PreToolUse takes the exec form on every platform; nothing else does off win32", () => {
    // The guard must fail CLOSED when the host is down (hooks/post-hook.mjs
    // classifies a PR write locally and denies it), and `|| true` cannot.
    // Spelled out literally for both branches — test/platform/coverage.test.mjs
    // reads this source for the platform names, not just the behaviour.
    assert.equal(hookNeedsExecForm("darwin", "PreToolUse"), true);
    assert.equal(hookNeedsExecForm("darwin", "PostToolUse"), false);
    assert.equal(hookNeedsExecForm("win32", "PreToolUse"), true);
    assert.equal(hookNeedsExecForm("win32", "PostToolUse"), true);
    for (const platform of ["darwin", "linux"]) {
      assert.equal(hookNeedsExecForm(platform, "PreToolUse"), true);
      for (const event of ["PostToolUse", "Stop", "SessionStart", "SessionEnd", "PreCompact"]) {
        assert.equal(hookNeedsExecForm(platform, event), false, `${platform}/${event}`);
      }
    }
    // win32 has no portable shell dialect at all, so everything is exec form.
    for (const event of ["PreToolUse", "PostToolUse", "Stop", null]) {
      assert.equal(hookNeedsExecForm("win32", event), true, `win32/${event}`);
    }
  });

  for (const file of FILES) {
    it(`${file}: darwin keeps every event but PreToolUse byte-identical`, () => {
      // PreToolUse is the ONE event rewritten off win32: it is the outbound
      // guard and must fail CLOSED when the host is unreachable, which
      // `cat | curl … || true` cannot do (it prints nothing and the command
      // runs — how Acme/infra#19937 was opened attached to nothing).
      // Everything else is still handed to the session exactly as committed.
      const config = read(file);
      const resolved = resolveHooksConfig("darwin", config, HOOKS_DIR);
      for (const [event, groups] of Object.entries(config.hooks ?? {})) {
        if (event === "PreToolUse") continue;
        assert.deepEqual(resolved.hooks[event], groups, `${event} must not be rewritten`);
      }
      assert.deepEqual(resolved.statusLine, config.statusLine);
    });

    it(`${file}: darwin's PreToolUse takes the exec form, every other entry the identity`, () => {
      const config = read(file);
      for (const [event, groups] of Object.entries(config.hooks ?? {})) {
        for (const group of groups) {
          for (const entry of group.hooks ?? []) {
            const out = hookCommandFor("darwin", entry, HOOKS_DIR, event);
            if (event !== "PreToolUse") {
              assert.equal(out, entry, `${event} entry must be the identity`);
              continue;
            }
            // Exec form: node + the script + the URL TEMPLATE verbatim, so the
            // `$VAR`s are expanded by post-hook.mjs from the session's own env.
            assert.equal(out.command, "node");
            assert.equal(out.args[0], `${HOOKS_DIR}/post-hook.mjs`);
            assert.equal(out.args[1], urlOf(entry));
            // No shell left in it — nothing to tokenize, nothing to deny open.
            assert.ok(!/\|\s*grep|\|\|\s*true|^cat\b/.test(out.command));
          }
        }
      }
    });

    it(`${file}: darwin's PreToolUse rewrite never drops an entry`, () => {
      // hookCommandFor returns null for a command it doesn't recognize, which
      // is how win32 sheds the MDM-cleanup one-liner. Off win32 that must never
      // happen: an unrecognized entry is handed back, not deleted.
      const config = read(file);
      const resolved = resolveHooksConfig("darwin", config, HOOKS_DIR);
      for (const [event, groups] of Object.entries(config.hooks ?? {})) {
        assert.equal(
          resolved.hooks[event].flatMap((g) => g.hooks).length,
          groups.flatMap((g) => g.hooks).length,
          `${event} lost an entry`
        );
      }
    });

    it(`${file}: darwin's commands are the exact strings on master`, () => {
      const config = read(file);
      assert.equal(config.statusLine.command, POSIX_STATUSLINE);
      for (const entry of entriesOf(config)) {
        const url = urlOf(entry);
        if (!url) continue; // the statusline and the MDM-cleanup one-liner
        assert.equal(
          entry.command,
          relaysDeny(url)
            ? posixGuard(url)
            : relaysBlock(url)
              ? posixBlock(url)
              : retries(file, url)
                ? posixRetry(url)
                : posixReport(url)
        );
        assert.equal(entry.args, undefined, "POSIX stays shell form");
      }
    });
  }
});

describe("hook command selection — the Windows branch", () => {
  for (const file of FILES) {
    const posix = () => read(file);
    const win = () => resolveHooksConfig("win32", read(file), "C:/sb/hooks");

    it(`${file}: the statusline is a Windows-runnable command`, () => {
      const { statusLine } = win();
      assert.equal(statusLine.command, "node");
      assert.deepEqual(statusLine.args, ["C:/sb/hooks/statusline-command.mjs"]);
    });

    it(`${file}: every report survives, to the same URL`, () => {
      const before = entriesOf(posix()).map(urlOf).filter(Boolean);
      const after = entriesOf(win()).map(urlOf).filter(Boolean);
      assert.deepEqual(after.sort(), before.sort(), "no reporting hook may be lost on win32");
      for (const entry of entriesOf(win())) {
        const url = urlOf(entry);
        if (!url) continue;
        assert.equal(entry.command, "node");
        assert.deepEqual(
          entry.args,
          ["C:/sb/hooks/post-hook.mjs", url, ...(retries(file, url) ? ["--retry-refused"] : [])]
        );
      }
    });

    it(`${file}: contains no bash, no pipe-to-cat and no || true`, () => {
      // The whole serialized config — command strings AND argument vectors.
      const serialized = JSON.stringify(win());
      assert.doesNotMatch(serialized, /\bbash\b/, "no bash on Windows");
      assert.doesNotMatch(serialized, /cat\s*\|/, "no pipe-to-cat on Windows");
      assert.doesNotMatch(serialized, /\|\|\s*true/, "no || true on Windows");
      assert.doesNotMatch(serialized, /\/dev\/null/, "no /dev/null on Windows");
      // Exec form is the point: a shell is never involved, so nothing can
      // tokenize these. Every entry must carry an argument vector.
      for (const entry of entriesOf(win())) assert.ok(Array.isArray(entry.args), entry.command);
    });

    it(`${file}: drops only what cannot run on Windows at all`, () => {
      const dropped = entriesOf(posix()).filter(
        (entry) => hookCommandFor("win32", entry, "C:/sb/hooks") === null
      );
      for (const entry of dropped) {
        // The one POSIX-only body: the MDM transcript cleanup, which greps paths
        // that do not exist on Windows. Non-essential by the HOOKS registry.
        assert.match(entry.command, /managed-settings/);
      }
      assert.equal(dropped.length, file === "settings.json" ? 1 : 0, JSON.stringify(dropped));
    });
  }

  it("collapses an event left with no runnable commands", () => {
    const only = {
      hooks: { SessionStart: [{ hooks: [{ type: "command", command: "grep -oE x /etc/y" }] }] },
    };
    assert.deepEqual(resolveHooksConfig("win32", only, "C:/sb/hooks").hooks, {});
  });

  it("does not mutate the config it is given", () => {
    const config = read("settings.json");
    const snapshot = JSON.stringify(config);
    resolveHooksConfig("win32", config, "C:/sb/hooks");
    assert.equal(JSON.stringify(config), snapshot);
  });
});

// ── the Windows commands, actually run ────────────────────────────────────

/** A stub host that records what the hooks POST to it. */
function stubHost() {
  const requests = [];
  const waiters = [];
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      requests.push({ method: req.method, url: req.url, type: req.headers["content-type"], body });
      res.writeHead(200, { "content-type": "application/json" });
      res.end("{}");
      for (const w of waiters.splice(0)) w();
    });
  });
  return {
    requests,
    listen: () =>
      new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve(`http://127.0.0.1:${server.address().port}`))),
    close: () => new Promise((resolve) => server.close(resolve)),
    /** Resolves once `n` requests have landed — no polling, no sleeps. */
    settled: (n) =>
      new Promise((resolve) => {
        const check = () => (requests.length >= n ? resolve() : waiters.push(check));
        check();
      }),
  };
}

const run = (cmd, args, { env = {}, input = "" } = {}) =>
  new Promise((resolve, reject) => {
    const child = spawn(cmd, args, {
      cwd: REPO_ROOT,
      env: { ...process.env, ...env },
      stdio: ["pipe", "pipe", "pipe"],
    });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (c) => (stdout += c));
    child.stderr.on("data", (c) => (stderr += c));
    child.on("error", reject);
    child.on("exit", (code) => resolve({ code, stdout, stderr }));
    child.stdin.end(input);
  });

describe("post-hook.mjs — the Windows report hook, run for real", () => {
  const host = stubHost();
  let base;

  before(async () => {
    base = await host.listen();
  });
  after(() => host.close());

  const STOP_URL = "$HOOK_BASE_URL/api/agent-hooks/Stop?run=$STACKBOARD_RUN_ID";
  const payload = JSON.stringify({ session_id: "abc", hook_event_name: "Stop" });
  const env = () => ({ HOOK_BASE_URL: base, STACKBOARD_RUN_ID: "run-42" });

  it("posts the payload to the URL its template names, expanding the environment", async () => {
    const { code } = await run(process.execPath, [path.join(HOOKS_DIR, "post-hook.mjs"), STOP_URL], {
      env: env(),
      input: payload,
    });
    assert.equal(code, 0);
    await host.settled(1);
    const req = host.requests.at(-1);
    assert.equal(req.method, "POST");
    assert.equal(req.url, "/api/agent-hooks/Stop?run=run-42");
    assert.equal(req.type, "application/json");
    assert.equal(req.body, payload);
  });

  it("makes the request the POSIX command makes, byte for byte", async () => {
    // The equivalence the deliverable rests on: same method, same URL, same body
    // from the shell form macOS runs and the exec form Windows runs.
    await run("/bin/sh", ["-c", posixReport(STOP_URL)], { env: env(), input: payload });
    await host.settled(2);
    const [win32Req, posixReq] = host.requests.slice(-2);
    assert.deepEqual(posixReq, win32Req);
  });

  it("exits 0 when the host is unreachable — the `|| true` a turn depends on", async () => {
    const { code } = await run(process.execPath, [path.join(HOOKS_DIR, "post-hook.mjs"), STOP_URL], {
      env: { HOOK_BASE_URL: "http://127.0.0.1:1", STACKBOARD_RUN_ID: "run-42" },
      input: payload,
    });
    assert.equal(code, 0);
  });

  it("forwards the WHOLE payload when the writer is slower than the spawn", async () => {
    // Regression, and a real one: this hook used a synchronous readFileSync(0).
    // fd 0 is a pipe whose non-blocking flag is shared with the parent that
    // created it, so a read issued BEFORE the writer writes raises EAGAIN — and
    // swallowing that posted an EMPTY body while still exiting 0. StackBoard
    // learns a session's state only from hooks, so the board silently stops
    // moving: the worst failure mode a hook has. It surfaced here as this file
    // failing about one run in three under parallel load.
    //
    // Reproducing it needs the reader to arrive before the writer, which a spawn
    // (tens of ms) always wins against an event-loop turn. Hence a real delay —
    // it is this test's SUBJECT, not a stand-in for a readiness signal. Note the
    // direction: too short a delay can only make the test weaker, never make it
    // fail spuriously, so it cannot flake red. Verified to fail against the
    // pre-fix implementation and pass against this one.
    const WRITER_LAG_MS = 300;
    const want = host.requests.length + 1;
    const child = spawn(process.execPath, [path.join(HOOKS_DIR, "post-hook.mjs"), STOP_URL], {
      cwd: REPO_ROOT,
      env: { ...process.env, ...env() },
      stdio: ["pipe", "ignore", "ignore"],
    });
    // A hook that gave up early is already gone by the time we write. Its EPIPE
    // must not throw, and its `exit` must be latched HERE — subscribing after
    // the delay would miss an exit that already happened and hang the runner
    // instead of failing the assertion.
    child.stdin.on("error", () => {});
    const exit = new Promise((r) => child.on("exit", r));
    await new Promise((r) => setTimeout(r, WRITER_LAG_MS));
    // Two chunks, so the drain has to concatenate rather than take the first read.
    const half = Math.ceil(payload.length / 2);
    child.stdin.write(payload.slice(0, half));
    child.stdin.end(payload.slice(half));

    assert.equal(await exit, 0);
    await host.settled(want);
    assert.equal(host.requests.at(-1).body, payload, "the hook dropped part of the payload");
  });
});

describe("statusline-command.mjs — the Windows statusline, run for real", () => {
  const host = stubHost();
  let base;
  let tmp;

  before(async () => {
    base = await host.listen();
    tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-statusline-"));
  });
  after(() => host.close());

  const INPUT = JSON.stringify({
    model: { display_name: "Opus 5", id: "claude-opus-5" },
    effort: { level: "high" },
    permissions: { defaultMode: "bypassPermissions" },
    context_window: { used_percentage: 42.4, context_window_size: 200000 },
    workspace: { current_dir: "/tmp/sb-fixture", added_dirs: [] },
  });

  const env = () => ({
    HOOK_BASE_URL: base,
    STACKBOARD_RUN_ID: "run-99",
    STACKBOARD_LAUNCHER_NAME: "Opus",
    STACKBOARD_SETTINGS: path.join(tmp, "settings.json"),
    TMPDIR: tmp,
    COLUMNS: "120",
  });

  const statusline = (extra = {}) =>
    run(process.execPath, [path.join(HOOKS_DIR, "statusline-command.mjs")], {
      env: { ...env(), ...extra },
      input: INPUT,
    });

  it("renders the launcher, model, effort, window and context bar", async () => {
    const { code, stdout } = await statusline();
    assert.equal(code, 0, "the statusline must never fail a session");
    assert.match(stdout, /Opus 5/);
    assert.match(stdout, /@high/);
    assert.match(stdout, /@200K/);
    assert.match(stdout, /42%/);
    assert.match(stdout, /bypass permissions on/);
    assert.match(stdout, /sb-fixture/);
  });

  it("clips every line to the terminal width", async () => {
    const { stdout } = await statusline({ COLUMNS: "40" });
    for (const line of stdout.split("\n")) {
      const visible = line.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, "");
      assert.ok(visible.length <= 37, `"${visible}" (${visible.length}) exceeds 40 − 3`);
    }
  });

  it("posts context usage to /api/runs/context and the model to /api/runs/model", async () => {
    await host.settled(2);
    const paths = host.requests.map((r) => r.url);
    assert.ok(paths.includes("/api/runs/context?run=run-99"), paths.join(" "));
    assert.ok(paths.includes("/api/runs/model?run=run-99"), paths.join(" "));
    const ctx = host.requests.find((r) => r.url.startsWith("/api/runs/context"));
    // 42.4% of a 200k window, the same arithmetic the .sh does with awk.
    assert.deepEqual(JSON.parse(ctx.body), { cwd: "/tmp/sb-fixture", tokens: 84800 });
    const model = host.requests.find((r) => r.url.startsWith("/api/runs/model"));
    assert.deepEqual(JSON.parse(model.body), {
      cwd: "/tmp/sb-fixture",
      modelId: "claude-opus-5",
      modelName: "Opus 5",
    });
  });

  it("debounces: an unchanged re-render reports nothing", async () => {
    const before = host.requests.length;
    await statusline();
    await statusline();
    assert.equal(host.requests.length, before, "the bar redraws far more often than it changes");
  });

  it("resolves a Bedrock ARN to its friendly name via the settings file", async () => {
    fs.writeFileSync(
      path.join(tmp, "settings.json"),
      JSON.stringify({
        providers: [
          {
            env: {
              ANTHROPIC_DEFAULT_SONNET_MODEL: "arn:aws:bedrock:us-east-1:1:profile/x",
              ANTHROPIC_DEFAULT_SONNET_MODEL_NAME: "Sonnet 4.5 (Bedrock)",
            },
          },
        ],
      })
    );
    const { stdout } = await run(process.execPath, [path.join(HOOKS_DIR, "statusline-command.mjs")], {
      env: env(),
      input: JSON.stringify({
        model: { display_name: "arn:aws:bedrock:us-east-1:1:profile/x", id: "arn:aws:bedrock:us-east-1:1:profile/x" },
      }),
    });
    assert.match(stdout, /Sonnet 4\.5 \(Bedrock\)/);
    assert.doesNotMatch(stdout, /arn:aws/);
  });
});

// macOS runs the .sh, Windows the .mjs, and "keep them in step" (the .mjs
// header) was a comment nothing could check. The .sh was then rewritten for cost
// — 29 processes a render down to 2 — which is exactly the edit that drifts a
// pair, so the bar each one DRAWS is compared byte for byte. It found one tie the
// two already rounded differently (72.5%); the last cases pin that.
describe(
  "statusline-command.sh and .mjs draw the same bar",
  { skip: process.platform === "win32" || spawnSync("jq", ["--version"]).status !== 0 },
  () => {
    const draw = async (script, input, columns, extraEnv = {}) => {
      const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-statusline-twin-"));
      const [cmd, args] = script.endsWith(".sh") ? ["bash", [script]] : [process.execPath, [script]];
      const { stdout } = await run(cmd, args, {
        env: {
          // Nothing to report to — this is about what is drawn — and nothing
          // inherited from an agent session running the suite.
          HOOK_BASE_URL: "",
          STACKBOARD_RUN_ID: "",
          STACKBOARD_LAUNCHER_NAME: "",
          STACKBOARD_TRACING: "",
          STACKBOARD_REMOTE_CONTROL: "",
          ANTHROPIC_API_KEY: "",
          ANTHROPIC_AUTH_TOKEN: "",
          CLAUDE_CODE_USE_BEDROCK: "",
          CLAUDE_CODE_USE_VERTEX: "",
          CLAUDE_CODE_USE_FOUNDRY: "",
          ...extraEnv,
          STACKBOARD_SETTINGS: path.join(tmp, "none.json"),
          TMPDIR: tmp,
          COLUMNS: String(columns),
          // The .sh reads $USER, the .mjs asks the OS: the same name for both.
          USER: os.userInfo().username,
        },
        input: JSON.stringify(input),
      });
      return stdout;
    };
    const ctx = (used, size = 200000) => ({ used_percentage: used, context_window_size: size });
    const CASES = [
      ["the full bar", { model: { id: "claude-opus-5[1m]", display_name: "Opus 5" }, workspace: { current_dir: "/tmp/w/SB-1/app", added_dirs: [] }, context_window: ctx(37, 1000000), effort: { level: "high" }, permissions: { defaultMode: "bypassPermissions" } }, 140],
      ["a multi-repo task", { model: { display_name: "Sonnet 5" }, workspace: { current_dir: "/tmp/w/SB-2/a", added_dirs: ["/tmp/w/SB-2/b", "/tmp/w/SB-2/c"] }, context_window: ctx(72.4) }, 100],
      ["a nearly full context", { model: { display_name: "Haiku 5" }, cwd: "/tmp/x", context_window: ctx(96) }, 60],
      ["over 100% and at 0%", { model: { display_name: "M" }, cwd: "/tmp/x", context_window: ctx(140) }, 80],
      ["a narrow terminal and a unicode path", { model: { id: "x" }, cwd: "/tmp/a b/ü/長い/path/that/keeps/going/and/going" }, 40],
      ["a terminal too narrow for the bar", { model: { display_name: "Opus 5" }, cwd: "/tmp/some/deep/dir", context_window: ctx(50), permissions: { defaultMode: "plan" } }, 22],
      ["no input at all", {}, 80],
      ["an Antigravity session", { product: "antigravity", model: { display_name: "Gemini 3 Flash" }, cwd: "/tmp/g", context_window: ctx(5, 1000000) }, 120],
      ["effort carried on the model", { model: { display_name: "Opus", effort: "max" }, cwd: "/tmp/x", permissions: { defaultMode: "acceptEdits" } }, 100],
      ["terminal_width from the input", { model: { display_name: "M" }, terminal_width: 50, cwd: "/tmp/quite/a/long/path/for/a/fifty/column/terminal/window" }, 200],
      ["a tie rounds to even: 72.5% reads 72%", { model: { display_name: "M" }, cwd: "/tmp/x", context_window: ctx(72.5) }, 100],
      ["…and 73.5% reads 74%", { model: { display_name: "M" }, cwd: "/tmp/x", context_window: ctx(73.5) }, 100],
    ];
    const SH = path.join(HOOKS_DIR, "statusline-command.sh");
    const MJS = path.join(HOOKS_DIR, "statusline-command.mjs");
    for (const [name, input, columns] of CASES) {
      it(name, async () => {
        const sh = await draw(SH, input, columns);
        assert.ok(sh.length > 0, "the .sh drew nothing");
        assert.equal(await draw(MJS, input, columns), sh);
      });
    }
    // Remote Control's blue [R]: drawn on a claude.ai login, never on an
    // API-key session (which ignores --remote-control).
    const rcInput = { model: { display_name: "Opus 5" }, cwd: "/tmp/x", context_window: ctx(40) };
    for (const [name, extraEnv, tagged] of [
      ["Remote Control draws a blue [R]", { STACKBOARD_REMOTE_CONTROL: "1" }, true],
      ["…but not on an API-key session", { STACKBOARD_REMOTE_CONTROL: "1", ANTHROPIC_AUTH_TOKEN: "sk-x" }, false],
    ]) {
      it(name, async () => {
        const sh = await draw(SH, rcInput, 100, extraEnv);
        assert.equal(sh.includes("\x1b[94m[R]"), tagged);
        assert.equal(await draw(MJS, rcInput, 100, extraEnv), sh);
      });
    }
    it("72.5% is drawn as 72%, by both", async () => {
      const bar = await draw(SH, { model: { display_name: "M" }, cwd: "/tmp/x", context_window: ctx(72.5) }, 100);
      assert.match(bar, /72%/);
    });
  }
);

describe("the call site goes through the resolver", () => {
  it("lib/hooks.ts reads process.platform once and passes it in", () => {
    const code = fs
      .readFileSync(path.join(REPO_ROOT, "lib", "hooks.ts"), "utf8")
      .replace(/\/\*[\s\S]*?\*\//g, "")
      .replace(/^\s*\/\/.*$/gm, "");
    assert.match(code, /const platform = process\.platform/);
    assert.match(code, /resolveHooksConfig\(platform,/);
    assert.match(code, /rewritesHookCommands\(platform\)/);
    assert.equal(
      (code.match(/process\.platform/g) ?? []).length,
      1,
      "the platform is read exactly once, at the call site"
    );
  });

  it("the scripts the Windows branch names exist", () => {
    for (const entry of entriesOf(resolveHooksConfig("win32", read("settings.json"), HOOKS_DIR))) {
      assert.ok(fs.existsSync(entry.args[0]), entry.args[0]);
    }
  });
});

describe("post-hook.mjs — the guard fails CLOSED on a PR write, run for real", () => {
  // The hole this closes: PreToolUse is itself a hook, so a host that is merely
  // restarting used to answer nothing and the shell command ran. A PR opened in
  // that window is attached to no task, forever — Acme/infra#19937.
  const SCRIPT = path.join(HOOKS_DIR, "post-hook.mjs");
  // Port 1 is privileged and nothing listens there: an unreachable host, with no
  // waiting around for a timeout.
  const DEAD = "http://127.0.0.1:1/api/agent-hooks/PreToolUse?run=1";

  const run = (url, payload) => {
    const res = spawnSync(process.execPath, [SCRIPT, url], {
      input: JSON.stringify(payload),
      encoding: "utf8",
      timeout: 20_000,
    });
    return { code: res.status, out: res.stdout ?? "" };
  };

  it("denies a gh pr create when the host is unreachable, naming the tool", () => {
    const { code, out } = run(DEAD, {
      tool_name: "Bash",
      tool_input: { command: 'gh pr create --base main --title "x" --body "y"' },
    });
    assert.equal(code, 0, "a hook must never fail the turn, even when it denies");
    const parsed = JSON.parse(out);
    assert.equal(parsed.hookSpecificOutput.permissionDecision, "deny");
    assert.match(parsed.hookSpecificOutput.permissionDecisionReason, /restarting/i);
    assert.match(parsed.hookSpecificOutput.permissionDecisionReason, /\bpr\b/);
  });

  it("denies a merge and a comment too — every PR write, not just create", () => {
    for (const command of ["gh pr merge --squash", 'gh pr comment 7 --body "x"']) {
      const { out } = run(DEAD, { tool_name: "Bash", tool_input: { command } });
      assert.equal(JSON.parse(out).hookSpecificOutput.permissionDecision, "deny", command);
    }
  });

  it("stays SILENT for a read, a non-Bash tool, and a non-PR command", () => {
    // Fail open everywhere else: a board that stops moving because the host
    // blinked is a far worse failure than one retried `gh` call.
    const cases = [
      { tool_name: "Bash", tool_input: { command: "gh pr view 7 --json state" } },
      { tool_name: "Bash", tool_input: { command: "npm test" } },
      { tool_name: "Read", tool_input: { file_path: "/tmp/x" } },
      { tool_name: "Bash", tool_input: {} },
      {},
    ];
    for (const payload of cases) {
      const { code, out } = run(DEAD, payload);
      assert.equal(code, 0);
      assert.equal(out.trim(), "", JSON.stringify(payload));
    }
  });

  it("never denies on a NON-PreToolUse event, whatever the command", () => {
    // Only the guard event fails closed. A Stop or PostToolUse report that
    // cannot reach the host is simply lost, exactly as before.
    const { out } = run("http://127.0.0.1:1/api/agent-hooks/PostToolUse?run=1", {
      tool_name: "Bash",
      tool_input: { command: "gh pr create --title x" },
    });
    assert.equal(out.trim(), "");
  });
});
