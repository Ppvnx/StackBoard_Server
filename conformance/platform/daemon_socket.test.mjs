/**
 * D16 / D20 — both branches of the PTY daemon transport, asserted on macOS.
 *
 * Built blind, like the rest of workstream C: there is no Windows box here.
 * What makes the win32 branch checkable anyway is that it's a decision taken
 * from an argument, and that its mechanism (`net`) treats a named pipe and a
 * filesystem socket identically — so the daemon exercised below on a real temp
 * socket is running the same listen/connect code that will take `\\.\pipe\…`.
 *
 * The daemon tests spawn the REAL `scripts/pty-daemon.mjs`, because the two
 * properties this card must not break — the daemon listens, and a client can
 * attach to it — are not provable from a resolver's return value. They set
 * `STACKBOARD_PTY_SOCK`, so they never touch `~/.stackboard/pty-daemon.sock`
 * nor any session on the real board. No fixed sleeps: the connect retries on
 * a real ECONNREFUSED/ENOENT until a failure deadline.
 */
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";
import { daemonSocket, isFilesystemSocket } from "../../lib/platform/daemon_socket.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const DAEMON = path.join(REPO_ROOT, "scripts", "pty-daemon.mjs");

// Prose about the rule isn't a violation of it.
const stripComments = (src) => src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

const tmpDir = () => fs.mkdtempSync(path.join(os.tmpdir(), "sb-daemon-sock-"));

describe("daemon socket resolution", () => {
  it("resolves ~/.stackboard/pty-daemon.sock on darwin", () => {
    assert.equal(
      daemonSocket("darwin", "/Users/jane"),
      path.join("/Users/jane", ".stackboard", "pty-daemon.sock")
    );
  });

  it("resolves the same socket path on linux", () => {
    assert.equal(daemonSocket("linux", "/home/robin"), "/home/robin/.stackboard/pty-daemon.sock");
  });

  it("resolves a named pipe on win32 — Windows has no Unix domain sockets in ~", () => {
    const addr = daemonSocket("win32", "C:\\Users\\robin");
    assert.ok(addr.startsWith("\\\\.\\pipe\\"), `expected a \\\\.\\pipe\\ name, got ${addr}`);
    // A pipe name may contain anything but a backslash, so the prefix must be
    // the only one — a Windows homedir parsed with POSIX rules would smuggle
    // `C:\Users\robin` in whole and produce an unlistenable name.
    assert.equal(addr.slice("\\\\.\\pipe\\".length).includes("\\"), false);
  });

  it("namespaces the win32 pipe per user — pipes are machine-global, ~ is not", () => {
    assert.notEqual(daemonSocket("win32", "C:\\Users\\robin"), daemonSocket("win32", "C:\\Users\\ada"));
  });

  it("still yields a usable pipe name for a root homedir", () => {
    assert.equal(daemonSocket("win32", "C:\\"), "\\\\.\\pipe\\stackboard-pty-daemon-default");
  });

  it("classifies addresses by shape, not platform — the env override may be either", () => {
    assert.equal(isFilesystemSocket(daemonSocket("darwin", os.homedir())), true);
    assert.equal(isFilesystemSocket(daemonSocket("win32", "C:\\Users\\robin")), false);
  });

  it("never reads process.platform inside lib/platform — the branch is an argument", () => {
    const code = stripComments(
      fs.readFileSync(path.join(REPO_ROOT, "lib", "platform", "daemon_socket.mjs"), "utf8")
    );
    assert.doesNotMatch(code, /process\.platform/);
  });
});

describe("the daemon and its client go through the one resolver", () => {
  for (const rel of ["lib/pty_daemon.ts", "scripts/pty-daemon.mjs"]) {
    it(`${rel} reads process.platform once and passes it in`, () => {
      const code = stripComments(fs.readFileSync(path.join(REPO_ROOT, rel), "utf8"));
      // The daemon hoists its one read into PLATFORM (its login-session
      // watchdog needs the same value); the client passes it straight in.
      assert.match(
        code,
        /daemonSocket\(\s*(?:process\.platform|PLATFORM)\b/,
        "must resolve via the shared resolver"
      );
      assert.equal(
        (code.match(/process\.platform/g) ?? []).length,
        1,
        "the platform is read exactly once, at the call site"
      );
      // The second copy this card exists to delete: no independently computed
      // socket path may come back.
      assert.doesNotMatch(code, /pty-daemon\.sock/, "the path lives in the resolver, nowhere else");
    });
  }
});

/** Connect to `sock`, retrying while the daemon is still coming up. */
async function connectWhenReady(sock, deadlineMs = 15_000) {
  const giveUpAt = Date.now() + deadlineMs;
  for (;;) {
    try {
      return await new Promise((resolve, reject) => {
        const c = net.createConnection(sock);
        c.once("connect", () => resolve(c));
        c.once("error", (e) => {
          c.destroy();
          reject(e);
        });
      });
    } catch (e) {
      if (Date.now() > giveUpAt) throw e;
      // Not up yet: nothing bound (ENOENT), or a stale inode still in the way
      // (ECONNREFUSED) that the daemon has not unlinked and replaced.
      if (e.code !== "ECONNREFUSED" && e.code !== "ENOENT") throw e;
      await new Promise((r) => setTimeout(r, 10));
    }
  }
}

/** One newline-JSON round trip: proves the daemon is really serving, not just bound. */
function listSessions(client) {
  return new Promise((resolve, reject) => {
    let buf = "";
    client.on("data", (chunk) => {
      buf += chunk.toString("utf8");
      const i = buf.indexOf("\n");
      if (i < 0) return;
      try {
        resolve(JSON.parse(buf.slice(0, i)));
      } catch (e) {
        reject(e);
      }
    });
    client.once("error", reject);
    client.write(JSON.stringify({ t: "list", reqId: 1 }) + "\n");
  });
}

describe("the daemon listens on the resolved address", () => {
  const running = [];
  after(() => running.forEach((c) => c.kill("SIGKILL")));

  const startDaemon = (sock) => {
    const child = spawn(process.execPath, [DAEMON], {
      cwd: REPO_ROOT,
      stdio: ["ignore", "ignore", "ignore"],
      env: { ...process.env, STACKBOARD_PTY_SOCK: sock },
    });
    running.push(child);
    return child;
  };

  it("creates the socket's parent directory, then serves on it", async () => {
    // The POSIX prep this card gates behind isFilesystemSocket: on a first-ever
    // run ~/.stackboard doesn't exist yet, and listen() would fail without it.
    const sock = path.join(tmpDir(), "nested", "pty-daemon.sock");
    startDaemon(sock);
    const client = await connectWhenReady(sock);
    try {
      assert.equal((await listSessions(client)).t, "sessions");
      assert.ok(fs.existsSync(sock), "the daemon must be bound at the resolved address");
    } finally {
      client.destroy();
    }
  });

  it("clears a stale socket left by a killed daemon", async () => {
    // The other half of the same prep: a SIGKILLed daemon leaves its socket
    // inode behind and the next listen() dies EADDRINUSE unless it is unlinked.
    // Made by a child that binds and is killed — server.close() would tidy up
    // and there would be nothing stale to test.
    const sock = path.join(tmpDir(), "pty-daemon.sock");
    const squatter = spawn(
      process.execPath,
      [
        "--input-type=module",
        "-e",
        `import net from "node:net";
         net.createServer().listen(${JSON.stringify(sock)}, () => process.stdout.write("up"));`,
      ],
      { stdio: ["ignore", "pipe", "inherit"] }
    );
    await new Promise((resolve) => squatter.stdout.once("data", resolve));
    squatter.kill("SIGKILL");
    await new Promise((resolve) => squatter.once("exit", resolve));
    assert.ok(fs.existsSync(sock), "the stale inode must outlive the killed daemon");

    startDaemon(sock);
    const client = await connectWhenReady(sock);
    try {
      assert.equal((await listSessions(client)).t, "sessions");
    } finally {
      client.destroy();
    }
  });

  it("keeps serving after its client disconnects — this is why restart is safe", async () => {
    // next-server bouncing drops the socket; the daemon must stay up so live
    // sessions survive and the new server re-attaches.
    const sock = path.join(tmpDir(), "pty-daemon.sock");
    startDaemon(sock);
    const first = await connectWhenReady(sock);
    assert.equal((await listSessions(first)).t, "sessions");
    await new Promise((resolve) => {
      first.once("close", resolve);
      first.destroy();
    });
    const second = await connectWhenReady(sock);
    try {
      assert.equal((await listSessions(second)).t, "sessions", "the daemon outlives its client");
    } finally {
      second.destroy();
    }
  });
});
