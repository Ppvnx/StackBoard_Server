/**
 * D15 / D20 — both branches of the restart trigger, asserted on macOS.
 *
 * This workstream is built blind: there is no Windows machine here. What makes
 * the win32 branch testable anyway is that it is a *decision* taken from an
 * argument, not from `process.platform`, and that its mechanism (`net`) treats
 * a named pipe and a filesystem socket identically — so the same listen/connect
 * code that will run against `\\.\pipe\…` is exercised below on a temp socket.
 *
 * No host, no fixed sleeps: every wait is on a real event (a signal, a socket
 * close, a child exit). The only timers are failure deadlines.
 */
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import {
  installRestartTrigger,
  listenForRestart,
  requestRestart,
  restartTrigger,
} from "../../lib/platform/restart.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const PLATFORM_DIR = path.join(REPO_ROOT, "lib", "platform");
const MODULE_URL = new URL("../../lib/platform/restart.mjs", import.meta.url).href;

// Prose about the rule isn't a violation of it — the module headers explain at
// length exactly what must not appear in their code.
const stripComments = (src) => src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

// A fresh socket path per use: a stale one would fail a listen for a reason
// that has nothing to do with the code under test.
let n = 0;
const tmpSock = () =>
  path.join(fs.mkdtempSync(path.join(os.tmpdir(), "sb-restart-")), `s${n++}.sock`);

const nextCall = () => {
  let fire;
  const called = new Promise((resolve) => {
    fire = resolve;
  });
  return { called, fn: (...args) => fire(args) };
};

describe("restart trigger resolution", () => {
  it("resolves the POSIX signal path on darwin", () => {
    assert.deepEqual(restartTrigger("darwin", 8442), { kind: "signal", signal: "SIGUSR2" });
  });

  it("resolves the same signal path on linux", () => {
    assert.equal(restartTrigger("linux", 8442).kind, "signal");
  });

  it("resolves a named pipe on win32 — Windows has no POSIX signals", () => {
    const trigger = restartTrigger("win32", 8442);
    assert.equal(trigger.kind, "channel");
    assert.equal(trigger.channel, "\\\\.\\pipe\\stackboard-restart-8442");
  });

  it("namespaces the win32 pipe by port, so two hosts don't collide", () => {
    assert.notEqual(restartTrigger("win32", 8442).channel, restartTrigger("win32", 8452).channel);
  });

  it("never reads process.platform inside lib/platform — the branch is an argument", () => {
    // The whole workstream rests on this: a branch that sniffs the platform
    // itself is one nobody on macOS can test. It binds every C card's module,
    // so this walks the directory rather than naming a file.
    for (const file of fs.readdirSync(PLATFORM_DIR)) {
      const code = stripComments(fs.readFileSync(path.join(PLATFORM_DIR, file), "utf8"));
      assert.doesNotMatch(code, /process\.platform/, `${file} must take the platform as an argument`);
    }
  });
});

describe("installRestartTrigger — the POSIX branch", () => {
  it("recycles the server when the supervisor is signalled", async () => {
    // Raised in a CHILD: `node --test` uses SIGUSR2 itself, so signalling this
    // process would tear the runner down. The child installs the trigger, fires
    // the real signal at itself, and can only exit 0 by way of the recycle.
    const source = `
      import { installRestartTrigger, restartTrigger } from ${JSON.stringify(MODULE_URL)};
      installRestartTrigger(restartTrigger("darwin", 8442), (reason) => {
        process.stdout.write(reason);
        process.exit(0);
      });
      process.kill(process.pid, "SIGUSR2");
      setTimeout(() => process.exit(1), 10_000);
    `;
    const child = spawn(process.execPath, ["--input-type=module", "-e", source], {
      cwd: REPO_ROOT,
      stdio: ["ignore", "pipe", "inherit"],
    });
    let out = "";
    child.stdout.on("data", (c) => (out += c));
    const [code] = await new Promise((resolve) => child.on("exit", (...a) => resolve(a)));
    assert.equal(code, 0, "the signal must reach the installed handler");
    assert.match(out, /SIGUSR2.*\/api\/restart/, "the recycle reason names the trigger");
  });

  it("uninstalls the handler it installed", () => {
    const { signal } = restartTrigger("darwin", 8442);
    const before = process.listenerCount(signal);
    const uninstall = installRestartTrigger(restartTrigger("darwin", 8442), () => {});
    assert.equal(process.listenerCount(signal), before + 1);
    uninstall();
    assert.equal(process.listenerCount(signal), before);
  });
});

describe("installRestartTrigger — the win32 branch", () => {
  it("recycles the server when the restart message arrives on the channel", async () => {
    const channel = tmpSock();
    const { called, fn } = nextCall();
    const uninstall = installRestartTrigger({ kind: "channel", channel }, fn);
    try {
      await requestRestart(channel);
      const [reason] = await called;
      assert.match(reason, /\/api\/restart/, "the recycle reason names the trigger");
    } finally {
      uninstall();
    }
  });

  it("ignores a connection that doesn't ask for a restart", async () => {
    const channel = tmpSock();
    let calls = 0;
    const close = listenForRestart(channel, () => calls++);
    try {
      await new Promise((resolve, reject) => {
        const sock = net.connect(channel, () => sock.end("hello"));
        sock.on("close", resolve);
        sock.on("error", reject);
      });
      assert.equal(calls, 0, "only the restart message may bounce the server");
    } finally {
      close();
    }
  });

  it("reports failure when no supervisor is listening", async () => {
    await assert.rejects(requestRestart(tmpSock()));
  });
});

describe("the supervisors and the route go through the resolver", () => {
  for (const rel of [
    "scripts/dev-with-log.mjs",
    "scripts/serve-with-log.mjs",
    "app/api/restart/route.ts",
  ]) {
    it(`${rel} reads process.platform only to pass it in`, () => {
      const code = stripComments(fs.readFileSync(path.join(REPO_ROOT, rel), "utf8"));
      assert.match(code, /restartTrigger\(\s*process\.platform/, "must resolve via the shared resolver");
      // Was "exactly once" while restart was the only decision in these files;
      // M0-F22 gave both supervisors a second one (freePort). The property that
      // matters is unchanged and now checked directly: every read is handed
      // straight to a resolver, so the file itself never branches on platform.
      for (const m of code.matchAll(/process\.platform/g)) {
        assert.match(
          code.slice(0, m.index),
          /\w\(\s*$/,
          "the platform is read only as an argument to a resolver, never branched on here"
        );
      }
    });
  }
});
