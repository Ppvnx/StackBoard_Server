/**
 * D19 / D20 — both branches of the four shelled-out Unix binaries, asserted on
 * macOS: the port-listener probe (`lsof` / `xargs kill -9`), the worktree-holder
 * sweep, the icon splitter's interpreter, and the toolbox terminal's login
 * shell.
 *
 * Built blind like the rest of workstream C: there is no Windows box here, so
 * the win32 branches are checked as decisions taken from an ARGUMENT — shape,
 * and the absence of the POSIX assumption. The POSIX branches get more than
 * shape: they kill a real listener, sweep a real cwd holder, spawn a real login
 * shell, and cut a real icon sheet, because "the resolver returns the right
 * string" is not the property this card must not break.
 *
 * The python3 assertions are the phase's ONE deliberate macOS behaviour change,
 * which the PRD requires be asserted rather than assumed: the Designer's icon
 * splitter breaks if the resolved interpreter lacks PIL, numpy or scipy.
 *
 * No host, no network, no fixed sleeps: every wait is on a real child exit.
 */
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";
import {
  anyListenerPids,
  anyListenerProbe,
  backgroundTaskGroups,
  canImportSplitterDeps,
  freePort,
  listenerPids,
  fileHolderProbe,
  localWorktreeSweep,
  loginSessionAlive,
  loginSessionAnswerOk,
  loginSessionProbe,
  loginShell,
  loginShellRun,
  processGroupProbe,
  parseListenerPids,
  portListenerProbe,
  python3Candidates,
  resolvePython3,
  terminateBackgroundTask,
  worktreeSweepScript,
} from "../../lib/platform/binaries.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const stripComments = (src) => src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

const tmpDirs = [];
const tmpDir = (tag) => {
  const d = fs.mkdtempSync(path.join(os.tmpdir(), `sb-${tag}-`));
  tmpDirs.push(d);
  return d;
};
after(() => {
  for (const d of tmpDirs) fs.rmSync(d, { recursive: true, force: true });
});

/** Resolve when `child` exits, or reject at the deadline. No polling, no sleeps. */
const exited = (child, ms = 15_000) =>
  new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error("child outlived the deadline")), ms);
    child.on("exit", (code, signal) => {
      clearTimeout(timer);
      resolve({ code, signal });
    });
  });

/* ------------------------------------------------------------------ *
 * 1. Port listeners
 * ------------------------------------------------------------------ */

describe("port-listener probe", () => {
  it("uses lsof, scoped to LISTEN, on darwin", () => {
    const { command, args } = portListenerProbe("darwin", 8442);
    assert.equal(command, "lsof");
    assert.deepEqual(args, ["-ti", ":8442", "-sTCP:LISTEN"]);
  });

  it("uses the same lsof form on linux", () => {
    assert.deepEqual(portListenerProbe("linux", 8442), portListenerProbe("darwin", 8442));
  });

  it("queries the OS directly on win32 — no lsof, no netstat|taskkill pipeline", () => {
    const { command, args } = portListenerProbe("win32", 8442);
    assert.equal(command, "powershell.exe");
    const line = args.join(" ");
    assert.match(line, /Get-NetTCPConnection/);
    assert.match(line, /-LocalPort 8442\b/);
    assert.match(line, /-State Listen\b/, "must not match clients connected to the port");
    assert.match(line, /OwningProcess/, "must yield pids Node can kill itself");
    for (const posix of [/\blsof\b/, /\bxargs\b/, /\bnetstat\b/, /\btaskkill\b/])
      assert.doesNotMatch(line, posix, `win32 branch must not shell out to ${posix}`);
  });

  it("never lets a port number in from the caller unsanitised", () => {
    // Both probes are execFile'd, not shelled — but the port still lands in a
    // PowerShell -Command string, so it must be a number by the time it does.
    assert.match(portListenerProbe("win32", "8442; rm -rf /").args.join(" "), /-LocalPort NaN\b/);
    assert.deepEqual(portListenerProbe("darwin", "8442; rm -rf /").args[1], ":NaN");
  });

  it("asks for EVERY listener in the same form, LISTEN-scoped, when no port is named", () => {
    assert.deepEqual(anyListenerProbe("darwin"), { command: "lsof", args: ["-ti", "TCP", "-sTCP:LISTEN"] });
    assert.deepEqual(anyListenerProbe("linux"), anyListenerProbe("darwin"));
    const line = anyListenerProbe("win32").args.join(" ");
    assert.match(line, /Get-NetTCPConnection -State Listen\b/);
    assert.doesNotMatch(line, /-LocalPort/, "no port filter at all, not a NaN one");
  });
});

describe("listener-pid parsing — one parser for both branches", () => {
  it("reads lsof -t output", () => {
    assert.deepEqual(parseListenerPids("5473\n5480\n"), [5473, 5480]);
  });

  it("reads Get-NetTCPConnection .OwningProcess output (CRLF)", () => {
    assert.deepEqual(parseListenerPids("5473\r\n5480\r\n"), [5473, 5480]);
  });

  it("dedupes — one server with several listening sockets is one pid", () => {
    assert.deepEqual(parseListenerPids("5473\n5473\n5473"), [5473]);
  });

  it("yields nothing for empty or non-numeric output", () => {
    assert.deepEqual(parseListenerPids(""), []);
    assert.deepEqual(parseListenerPids("\n  \n"), []);
    assert.deepEqual(parseListenerPids("lsof: WARNING\n"), []);
    assert.deepEqual(parseListenerPids(undefined), []);
  });
});

describe("listenerPids on this machine", () => {
  it("finds the pid of a real listener, and only while it is listening", async () => {
    const server = net.createServer();
    await new Promise((r) => server.listen(0, "127.0.0.1", r));
    const { port } = server.address();
    try {
      assert.ok(
        listenerPids(process.platform, port).includes(process.pid),
        `expected this process (${process.pid}) among the listeners on :${port}`
      );
    } finally {
      await new Promise((r) => server.close(r));
    }
    assert.deepEqual(listenerPids(process.platform, port), []);
  });

  it("reports nothing rather than throwing when the probe finds nothing", () => {
    // Port 1 needs root to bind, so nothing local is listening on it.
    assert.deepEqual(listenerPids(process.platform, 1), []);
  });

  it("finds that listener through the darwin branch specifically", async () => {
    // The test above rides process.platform, so it proves whichever branch this
    // machine happens to be. Naming the branch pins that it is lsof's output
    // being parsed, not an ambient default.
    const server = net.createServer();
    await new Promise((r) => server.listen(0, "127.0.0.1", r));
    const { port } = server.address();
    try {
      assert.ok(listenerPids("darwin", port).includes(process.pid));
    } finally {
      await new Promise((r) => server.close(r));
    }
  });

  it("degrades to nothing on win32 here, where the probe binary is absent", () => {
    // powershell.exe does not exist on macOS, so this is the ENOENT path. A port
    // sweep must never be fatal — a supervisor that throws here never boots.
    assert.deepEqual(listenerPids("win32", 1), []);
    assert.deepEqual(anyListenerPids("win32"), []);
  });

  it("anyListenerPids sees that same listener among every one on the machine", async () => {
    const server = net.createServer();
    await new Promise((r) => server.listen(0, "127.0.0.1", r));
    try {
      assert.ok(anyListenerPids("darwin").includes(process.pid));
    } finally {
      await new Promise((r) => server.close(r));
    }
  });
});

describe("freePort — the Node-side replacement for `lsof | xargs kill -9`", () => {
  it("kills the process listening on the port and leaves it bindable", async () => {
    // A REAL child holding a REAL port, killed through the real code path the
    // predev/preserve scripts now run. Its port is printed on stdout so the
    // test never guesses one and never races a fixed sleep.
    const child = spawn(
      process.execPath,
      [
        "-e",
        `const net=require("node:net");const s=net.createServer();` +
          `s.listen(0,"127.0.0.1",()=>console.log(s.address().port));setInterval(()=>{},1000);`,
      ],
      { stdio: ["ignore", "pipe", "ignore"] }
    );
    const port = await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error("child never reported a port")), 15_000);
      child.stdout.on("data", (d) => {
        const n = Number(String(d).trim());
        if (n > 0) {
          clearTimeout(timer);
          resolve(n);
        }
      });
    });

    assert.deepEqual(freePort(process.platform, port), [child.pid]);
    const { signal } = await exited(child);
    assert.equal(signal, "SIGKILL");
    assert.deepEqual(listenerPids(process.platform, port), []);
  });

  it("is a no-op on a free port", () => {
    assert.deepEqual(freePort(process.platform, 1), []);
    assert.deepEqual(freePort("darwin", 1), []);
  });

  it("leaves a live macOS listener alone when asked for the win32 branch", async () => {
    // The win32 probe cannot see a macOS socket, so it must report nothing and
    // kill nothing. The failure this guards against is the opposite: a branch
    // that mis-parses foreign output into pids and SIGKILLs them.
    const server = net.createServer();
    await new Promise((r) => server.listen(0, "127.0.0.1", r));
    const { port } = server.address();
    try {
      assert.deepEqual(freePort("win32", port), []);
      assert.ok(server.listening, "the win32 branch killed a listener it cannot even see");
    } finally {
      await new Promise((r) => server.close(r));
    }
  });
});

/* ------------------------------------------------------------------ *
 * 2. Worktree holders
 * ------------------------------------------------------------------ */

describe("worktree-holder sweep", () => {
  it("runs through sh on darwin", () => {
    const sweep = localWorktreeSweep("darwin", "'/tmp/wt'");
    assert.equal(sweep.command, "sh");
    assert.equal(sweep.args[0], "-c");
    assert.equal(sweep.args[1], worktreeSweepScript("'/tmp/wt'"));
  });

  it("keeps both POSIX scan strategies — /proc on linux, lsof where there is none", () => {
    const script = worktreeSweepScript("'/tmp/wt'");
    assert.match(script, /\/proc\/\[0-9\]\*/);
    assert.match(script, /lsof -t -a -d cwd \+D/);
    assert.match(script, /kill -TERM/);
    assert.match(script, /kill -KILL/);
  });

  it("declines on win32 rather than shipping a scan Windows cannot run", () => {
    // Windows exposes no other process's cwd, so there is no branch to take —
    // and killWorktreeProcesses is best-effort by construction.
    assert.equal(localWorktreeSweep("win32", "'C:\\\\wt'"), null);
  });

  it("actually kills a process whose cwd is under the worktree", async () => {
    const wt = tmpDir("wt");
    const holder = spawn("sleep", ["60"], { cwd: wt, stdio: "ignore" });
    const bystander = spawn("sleep", ["60"], { cwd: os.tmpdir(), stdio: "ignore" });
    try {
      // Both exit promises are attached BEFORE the sweep runs: `exit` fires
      // once, and the holder dies on TERM while we are still awaiting the
      // sweeper's own 2s TERM→KILL grace.
      const holderExit = exited(holder, 30_000);
      const sweep = localWorktreeSweep(process.platform, `'${wt}'`);
      const sweeper = spawn(sweep.command, sweep.args, { stdio: "ignore" });
      await exited(sweeper, 30_000);
      await holderExit;
      assert.equal(bystander.exitCode, null, "a process outside the worktree must survive");
    } finally {
      holder.kill("SIGKILL");
      bystander.kill("SIGKILL");
    }
  });
});

/* ------------------------------------------------------------------ *
 * 3. python3
 * ------------------------------------------------------------------ */

describe("background-task termination", () => {
  it("asks lsof who holds the log open on darwin", () => {
    const probe = fileHolderProbe("darwin", "/tmp/x/b1.output");
    assert.equal(probe.command, "lsof");
    assert.deepEqual(probe.args, ["-t", "/tmp/x/b1.output"]);
  });

  it("declines on win32 rather than shipping a probe Windows cannot run", () => {
    // No built-in reports an open file's holders, and there are no process
    // groups to signal even once you have a pid.
    assert.equal(fileHolderProbe("win32", "C:\\x\\b1.output"), null);
    assert.equal(processGroupProbe("win32", [1234]), null);
    assert.deepEqual(backgroundTaskGroups("win32", "C:\\x\\b1.output"), []);
    assert.deepEqual(terminateBackgroundTask("win32", "C:\\x\\b1.output"), []);
  });

  it("asks ps for the GROUP of each holder, and nothing for no holders", () => {
    const probe = processGroupProbe("darwin", [11, 22]);
    assert.equal(probe.command, "ps");
    assert.deepEqual(probe.args, ["-o", "pgid=", "-p", "11,22"]);
    assert.equal(processGroupProbe("darwin", []), null);
  });

  it("reports nothing for a file no process is writing", () => {
    const file = path.join(tmpDir("bg"), "quiet.output");
    fs.writeFileSync(file, "finished\n");
    // The POSIX branch named explicitly, not through `process.platform`: this is
    // the darwin half of the both-branches claim `test/platform/coverage` holds
    // every resolver to, and it reads the same on any POSIX host — nothing holds
    // the file, so `lsof` answers nothing, which is the same answer it gives for
    // a command that has already exited.
    assert.deepEqual(backgroundTaskGroups("darwin", file), []);
    assert.deepEqual(terminateBackgroundTask("darwin", file), []);
  });

  it("finds and kills the process GROUP writing the log, children included", async () => {
    const file = path.join(tmpDir("bg"), "live.output");
    const out = fs.openSync(file, "a");
    // `detached` puts it in its own group — which is what Claude Code does for
    // a background command, and what makes signalling the group meaningful.
    const holder = spawn("/bin/sh", ["-c", "while :; do echo tick; sleep 1; done"], {
      detached: true,
      stdio: ["ignore", out, out],
    });
    fs.closeSync(out);
    try {
      const exit = exited(holder, 30_000);
      // Give the shell a moment to open the fd before asking who holds it.
      await new Promise((r) => setTimeout(r, 300));

      const groups = backgroundTaskGroups(process.platform, file);
      assert.ok(groups.includes(holder.pid), "the holder's own group must be found");

      const signalled = terminateBackgroundTask(process.platform, file);
      assert.ok(signalled.includes(holder.pid));
      await exit;
    } finally {
      try {
        process.kill(-holder.pid, "SIGKILL");
      } catch {
        /* already dead — the point of the test */
      }
    }
  });

  it("never signals group 0, group 1 or the host's own group", () => {
    // A stale probe answer must not be able to take the server down with the
    // task. Asserted on the source because manufacturing a pgid-0 answer means
    // faking lsof.
    const src = fs.readFileSync(
      path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "..", "lib", "platform", "binaries.mjs"),
      "utf8"
    );
    assert.match(src, /pgid <= 1 \|\| pgid === own/);
  });
});

describe("python3 resolution", () => {
  it("tries PATH first on darwin, with the system interpreter only as a fallback", () => {
    const candidates = python3Candidates("darwin");
    assert.deepEqual(candidates[0], ["python3"], "PATH comes first, per the PRD");
    assert.ok(
      candidates.some((c) => c[0] === "/usr/bin/python3"),
      "macOS must keep a known-good fallback — PATH's python3 may lack scipy"
    );
  });

  it("resolves from PATH on linux the same way", () => {
    assert.deepEqual(python3Candidates("linux")[0], ["python3"]);
  });

  it("names no POSIX path on win32", () => {
    const candidates = python3Candidates("win32");
    assert.deepEqual(candidates[0], ["python"]);
    for (const c of candidates)
      assert.doesNotMatch(c[0], /^\//, `${c[0]} is a POSIX path, not a Windows command`);
    assert.ok(
      candidates.some((c) => c[0] === "py"),
      "the py launcher is the fallback when python.exe is not on PATH"
    );
  });

  it("resolves to an interpreter that can import PIL, numpy and scipy", (t) => {
    // The phase's ONE deliberate macOS behaviour change, asserted not assumed:
    // the Designer's icon splitter breaks silently if this stops holding.
    const candidates = python3Candidates(process.platform);
    if (!candidates.some((c) => canImportSplitterDeps([c[0], ...c.slice(1), "-c", "pass"])))
      return t.skip("no python3 on this machine at all — nothing to assert");
    const resolved = resolvePython3(process.platform).split(" ");
    assert.ok(
      canImportSplitterDeps(resolved),
      `${resolved.join(" ")} cannot import PIL/numpy/scipy — the icon splitter would break`
    );
  });

  it("memoises — the resolution spawns interpreters and feeds a module-level default", () => {
    assert.equal(resolvePython3(process.platform), resolvePython3(process.platform));
  });

  it("resolves a darwin interpreter that is one of the darwin candidates", () => {
    const resolved = resolvePython3("darwin");
    assert.ok(
      python3Candidates("darwin").some((c) => c.join(" ") === resolved),
      `${resolved} is not one of the darwin candidates`
    );
  });

  it("resolves a win32 interpreter naming no POSIX path, even resolved from here", () => {
    // Runs the real win32 branch on this Mac: neither `python` (with the deps)
    // nor `py -3` is expected to answer, so it must fall back within its OWN
    // candidate list rather than leaking /usr/bin/python3 back in.
    const resolved = resolvePython3("win32");
    assert.doesNotMatch(resolved, /\/usr\/bin\/python3/);
    assert.ok(
      python3Candidates("win32").some((c) => c.join(" ") === resolved),
      `${resolved} is not one of the win32 candidates`
    );
  });

  it("still cuts a real icon sheet under the resolved interpreter", (t) => {
    const python = resolvePython3(process.platform).split(" ");
    if (!canImportSplitterDeps(python)) return t.skip("no interpreter with PIL/numpy/scipy here");
    const dir = tmpDir("icons");
    const sheet = path.join(dir, "sheet.png");
    // Two well-separated blobs on a white background — the shape the splitter
    // is built for, small enough to stay fast.
    execFileSync(
      python[0],
      [
        ...python.slice(1),
        "-c",
        "from PIL import Image, ImageDraw; im = Image.new('RGB', (400, 200), 'white'); " +
          "d = ImageDraw.Draw(im); d.ellipse([30, 50, 130, 150], fill='red'); " +
          "d.ellipse([270, 50, 370, 150], fill='blue'); im.save('" +
          sheet +
          "')",
      ],
      { stdio: "ignore" }
    );
    execFileSync(python[0], [...python.slice(1), path.join(REPO_ROOT, "scripts", "split_icons.py"), sheet, "--outdir", dir, "--prefix", "ic"], {
      stdio: "ignore",
    });
    const cut = fs.readdirSync(dir).filter((f) => f.startsWith("ic_") && f.endsWith(".png"));
    assert.equal(cut.length, 2, `expected two icons, got ${cut.join(", ") || "none"}`);
  });
});

/* ------------------------------------------------------------------ *
 * 4. Login shell
 * ------------------------------------------------------------------ */

describe("toolbox terminal login shell", () => {
  it("honours $SHELL with -l on darwin", () => {
    assert.deepEqual(loginShell("darwin", { SHELL: "/bin/bash" }), {
      command: "/bin/bash",
      args: ["-l"],
    });
  });

  it("falls back to /bin/zsh when $SHELL is unset", () => {
    assert.deepEqual(loginShell("darwin", {}), { command: "/bin/zsh", args: ["-l"] });
    assert.deepEqual(loginShell("darwin"), { command: "/bin/zsh", args: ["-l"] });
  });

  it("spawns a real login shell on this machine", () => {
    const { command, args } = loginShell(process.platform, process.env);
    const out = execFileSync(command, [...args, "-c", "printf ok"], { encoding: "utf8" });
    assert.equal(out.trim(), "ok");
  });

  it("uses PowerShell and no login flag on win32 — Windows has neither $SHELL nor -l", () => {
    const { command, args } = loginShell("win32", { SHELL: "/bin/zsh" });
    assert.equal(command, "powershell.exe");
    assert.equal(args.includes("-l"), false);
    assert.doesNotMatch(command, /^\//, "must not be a POSIX path");
  });
});

describe("one command through the login shell", () => {
  it("is `$SHELL -lc <command>` on darwin", () => {
    assert.deepEqual(loginShellRun("darwin", "claude plugin list", { SHELL: "/bin/bash" }), {
      command: "/bin/bash",
      args: ["-lc", "claude plugin list"],
    });
  });

  it("is PowerShell -Command on win32, non-interactive so it cannot sit on a prompt", () => {
    const { command, args } = loginShellRun("win32", "claude plugin list");
    assert.equal(command, "powershell.exe");
    assert.deepEqual(args, ["-NoLogo", "-NonInteractive", "-Command", "claude plugin list"]);
    assert.equal(args.includes("-lc"), false, "there is no -lc on PowerShell");
  });

  // The whole reason this exists: a host launched from the installed .app is a
  // launchd child with the system PATH, where every tool the user installed is
  // ENOENT. A direct spawn works in a checkout all day and fails for everyone
  // who installed the DMG — the login shell sources the profile that fixes it.
  //
  // So what is asserted is the PATH, not a named tool: `zsh -lc` is a
  // NON-INTERACTIVE login shell, which sources `.zprofile` and `.zshenv` but
  // never `.zshrc` — picking any one binary makes the test a bet on which of
  // those files that machine's installer wrote to.
  it("runs under a PATH the minimal one does not have — the installed-.app case", () => {
    const minimal = "/usr/bin:/bin:/usr/sbin:/sbin";
    const bare = { ...process.env, PATH: minimal };
    const { command, args } = loginShellRun(process.platform, "printf %s \"$PATH\"", bare);
    const resolved = execFileSync(command, args, { encoding: "utf8", env: bare }).trim();
    assert.ok(resolved.length > minimal.length, `login shell extended PATH: ${resolved}`);
    for (const dir of minimal.split(":")) assert.ok(resolved.includes(dir), `kept ${dir}`);
  });
});

/* ------------------------------------------------------------------ *
 * 5. The call sites go through the resolvers
 * ------------------------------------------------------------------ */

/* ------------------------------------------------------------------ *
 * 5. Login-session liveness — the PTY daemon's watchdog probe
 * ------------------------------------------------------------------ */

describe("login-session probe", () => {
  it("is `id -un` on darwin — the smallest child that needs opendirectoryd", () => {
    assert.deepEqual(loginSessionProbe("darwin"), { command: "id", args: ["-un"] });
  });
  it("does not exist on win32 or linux — nothing there dies with a login session", () => {
    assert.equal(loginSessionProbe("win32"), null);
    assert.equal(loginSessionProbe("linux"), null);
  });
  it("reads a name as alive and a bare uid (id -un's fallback) as dead", () => {
    assert.equal(loginSessionAnswerOk("jane.roe\n"), true);
    assert.equal(loginSessionAnswerOk("502\n"), false);
    assert.equal(loginSessionAnswerOk(""), false);
  });
  it("is trivially alive where there is no probe, and spawns nothing", () => {
    assert.equal(loginSessionAlive("win32"), true);
  });
  it("on darwin, trusts the probe: a fake `id` answering the uid reads as dead", { skip: process.platform !== "darwin" }, () => {
    assert.equal(loginSessionAlive("darwin"), true, "this terminal's own login session");
    const bin = tmpDir("dead-id");
    fs.writeFileSync(path.join(bin, "id"), "#!/bin/sh\necho 502\nexit 1\n", { mode: 0o755 });
    const PATH = process.env.PATH;
    process.env.PATH = `${bin}:${PATH}`;
    try {
      assert.equal(loginSessionAlive("darwin"), false);
    } finally {
      process.env.PATH = PATH;
    }
  });
});

describe("the call sites read process.platform once and pass it in", () => {
  for (const [rel, pattern] of [
    ["package.json", /"predev":\s*"node scripts\/free-port\.mjs"/],
    ["scripts/free-port.mjs", /freePort\(\s*process\.platform/],
    ["scripts/dev-with-log.mjs", /freePort\(\s*process\.platform/],
    ["scripts/serve-with-log.mjs", /freePort\(\s*process\.platform/],
    ["scripts/dev-all.mjs", /freePort\(\s*process\.platform/],
    ["cli/stackboard.mjs", /listenerPids\(\s*process\.platform/],
    ["lib/ssh.ts", /localWorktreeSweep\(\s*process\.platform/],
    ["lib/terminal.ts", /loginShell\(\s*process\.platform/],
    ["lib/settings.ts", /resolvePython3\(\s*process\.platform/],
    // The daemon reads process.platform ONCE into PLATFORM (daemon_socket.test pins that).
    ["scripts/pty-daemon.mjs", /loginSessionAlive\(\s*PLATFORM\b/],
  ]) {
    it(`${rel} resolves through lib/platform`, () => {
      const code = stripComments(fs.readFileSync(path.join(REPO_ROOT, rel), "utf8"));
      assert.match(code, pattern);
    });
  }

  for (const rel of ["lib/ssh.ts", "lib/terminal.ts", "lib/settings.ts", "cli/stackboard.mjs"]) {
    it(`${rel} keeps no hard-coded POSIX binary of its own`, () => {
      const code = stripComments(fs.readFileSync(path.join(REPO_ROOT, rel), "utf8"));
      for (const posix of [/\blsof\b/, /\bxargs\b/, /\/usr\/bin\/python3\b/, /process\.env\.SHELL/])
        assert.doesNotMatch(code, posix);
    });
  }
});
