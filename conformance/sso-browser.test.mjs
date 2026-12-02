/**
 * The approval clicker, against a synthetic consent page.
 *
 * This is the part of zero-touch SSO with no compile-time safety net: a
 * regex over button text, clicking through a page nobody here controls. The
 * test stands up a two-step consent flow of the shape AWS and NetBird use —
 * "Confirm and continue", then "Allow access" — and asserts the clicker walks
 * it, ignores the decoys, and stops when the waiting CLI says it is done.
 *
 * Skipped where Chrome isn't installed; it drives a real browser, not a mock,
 * because a mock of Chrome would only ever test the mock.
 */
import test from "node:test";
import { execSync } from "node:child_process";
import assert from "node:assert/strict";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { existsSync, lstatSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { hostname, tmpdir } from "node:os";
import { join } from "node:path";
import { approveInBrowser, clearStaleProfileLock, findChrome, HEADFUL_ABANDONED_MS, readSavedCookies, reclaimProfile, toCookieParams } from "../lib/sso_browser.mjs";

const chrome = findChrome();
const opts = { skip: chrome ? false : "no Chrome/Chromium on this machine" };

/** A consent flow: step 1 confirms, step 2 allows, then it is approved. */
function consentServer() {
  let step = 0;
  const page = () =>
    step === 0
      ? `<h1>Authorize request</h1>
         <button disabled>Allow access</button>
         <a href="#">Cancel</a>
         <button onclick="location='/next'">Confirm and continue</button>`
      : step === 1
        ? `<h1>Grant access?</h1>
           <a href="#">Learn more</a>
           <button onclick="location='/done'">Allow access</button>`
        : `<h1>Request approved</h1>`;
  const server = http.createServer((req, res) => {
    if (req.url === "/next") step = 1;
    if (req.url === "/done") step = 2;
    res.writeHead(200, { "content-type": "text/html" });
    res.end(`<!doctype html><meta charset=utf-8>${page()}`);
  });
  return { server, approved: () => step === 2 };
}

test("the clicker walks a two-step consent flow and ignores the decoys", opts, async () => {
  const { server, approved } = consentServer();
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const url = `http://127.0.0.1:${server.address().port}/`;
  const profileDir = path.join(os.tmpdir(), `sso-browser-test-${process.pid}`);

  const lines = [];
  try {
    const res = await approveInBrowser({
      url,
      profileDir,
      // The real oracle: the login subprocess exiting. Here, the page reaching
      // its approved state stands in for it.
      done: () => approved(),
      timeoutMs: 30_000,
      log: (line) => lines.push(line),
    });
    assert.equal(res.ok, true, res.detail);
    assert.deepEqual(res.clicked, ["Confirm and continue", "Allow access"]);
    // ONE tab. Chrome is launched at about:blank so the saved cookies can be
    // set before anything loads, and the url used to go into a SECOND target —
    // so a headful sign-in put two windows on screen and the blank one is the
    // one that got closed. The popup counter is the witness: it starts at 1
    // and only logs a change, so a second tab would have said so on the first
    // poll.
    assert.deepEqual(
      lines.filter((l) => l.includes("page target(s)")),
      [],
      "the url navigates the tab Chrome already opened"
    );
  } finally {
    server.close();
  }
});

test("it reports WHY nothing happened on a page with nothing to approve", opts, async () => {
  // The signed-out case: Okta shows its own login form, there is no consent
  // button, and the renewal must say so rather than fail blank — that message
  // is what tells the user to re-seed the profile with `--headful`.
  const server = http.createServer((_req, res) => {
    res.writeHead(200, { "content-type": "text/html" });
    res.end("<!doctype html><meta charset=utf-8><h1>Sign in to Okta</h1><p>Session expired.</p>");
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const url = `http://127.0.0.1:${server.address().port}/`;

  try {
    const res = await approveInBrowser({
      url,
      profileDir: path.join(os.tmpdir(), `sso-browser-test-empty-${process.pid}`),
      done: () => false,
      timeoutMs: 6_000,
    });
    assert.equal(res.ok, false);
    assert.deepEqual(res.clicked, []);
    assert.match(res.detail, /signed out of the IdP/);
  } finally {
    server.close();
  }
});

// ── the profile lock ──────────────────────────────────────────────────────
//
// Chrome marks a profile in use with `SingletonLock` → `<hostname>-<pid>`, and
// a KILLED Chrome leaves it behind. The approval profile is killed routinely
// (the headful sign-in ends when the window closes; a timed-out pass SIGKILLs
// its child), and the next launch then hands off to an instance that is not
// there and never opens its debugger — "Chrome's debugger never came up", on
// every pass, for ever, with a perfectly good Okta cookie inside the profile.
/** The lock is a SYMLINK to `<hostname>-<pid>`, a path that never exists — so
 *  `existsSync` (which follows links) answers false either way. Ask about the
 *  link itself. */
const lockPresent = (dir) => {
  try {
    return lstatSync(join(dir, "SingletonLock")).isSymbolicLink();
  } catch {
    return false;
  }
};

test("clears a profile lock whose process is gone", () => {
  const dir = mkdtempSync(join(tmpdir(), "sb-sso-lock-"));
  symlinkSync(`${hostname()}-999999`, join(dir, "SingletonLock"));
  writeFileSync(join(dir, "SingletonCookie"), "x");
  assert.equal(clearStaleProfileLock(dir, () => false), true);
  assert.equal(lockPresent(dir), false);
  assert.equal(existsSync(join(dir, "SingletonCookie")), false, "the whole set goes, not just the link");
  rmSync(dir, { recursive: true, force: true });
});

test("leaves a live instance's lock alone", () => {
  const dir = mkdtempSync(join(tmpdir(), "sb-sso-lock-"));
  symlinkSync(`${hostname()}-${process.pid}`, join(dir, "SingletonLock"));
  assert.equal(clearStaleProfileLock(dir, () => true), false);
  assert.equal(lockPresent(dir), true, "never evict a running Chrome");
  rmSync(dir, { recursive: true, force: true });
});

// A lock written somewhere else cannot name a process here, whatever the pid
// happens to be doing on this machine.
test("treats another machine's lock as stale", () => {
  const dir = mkdtempSync(join(tmpdir(), "sb-sso-lock-"));
  symlinkSync(`some-other-box-${process.pid}`, join(dir, "SingletonLock"));
  assert.equal(clearStaleProfileLock(dir, () => true), true);
  rmSync(dir, { recursive: true, force: true });
});

test("no lock at all is not an error", () => {
  const dir = mkdtempSync(join(tmpdir(), "sb-sso-lock-"));
  assert.equal(clearStaleProfileLock(dir), false);
  rmSync(dir, { recursive: true, force: true });
});

// The approval browser is spawned detached, so a host restart mid-sweep leaves
// it running and holding the profile — alive, so not "stale", and every later
// pass died on it until someone found the orphan by hand. Our own previous
// headless Chrome is evicted; a headful one (a human may be signing in) and a
// Chrome we never recorded are left alone, and the pass says so.
test("evicts its own orphaned headless Chrome, and only that", () => {
  const mk = (owner) => {
    const dir = mkdtempSync(join(tmpdir(), "sb-sso-claim-"));
    symlinkSync(`${hostname()}-4242`, join(dir, "SingletonLock"));
    if (owner) writeFileSync(join(dir, ".stackboard-chrome.json"), JSON.stringify(owner));
    return dir;
  };
  const killed = [];
  const opts = { alive: () => true, kill: (pid) => killed.push(pid) };

  let dir = mk({ pid: 4242, headful: false });
  assert.deepEqual(reclaimProfile(dir, opts), { action: "killed", pid: 4242, headful: false });
  assert.deepEqual(killed, [4242]);
  assert.equal(lockPresent(dir), false, "the lock goes with the orphan");
  rmSync(dir, { recursive: true, force: true });

  const now = 1_800_000_000_000;
  dir = mk({ pid: 4242, headful: true, startedAt: now - 60_000 });
  assert.deepEqual(
    reclaimProfile(dir, { ...opts, now }),
    { action: "busy", pid: 4242, headful: true },
    "a sign-in window is someone's"
  );
  assert.equal(lockPresent(dir), true);
  rmSync(dir, { recursive: true, force: true });

  // …but not for ever. A headful run is left open on purpose when it does not
  // finish, and nothing reaped it: one walked-away sign-in locked the keeper
  // out permanently. Closing the window does not even end it — on macOS that
  // leaves Chrome alive with zero page targets, still holding the lock, which
  // is how this was found (pid 87428, open from 13:49, every pass skipped).
  dir = mk({ pid: 4242, headful: true, startedAt: now - HEADFUL_ABANDONED_MS });
  assert.deepEqual(
    reclaimProfile(dir, { ...opts, now }),
    { action: "killed", pid: 4242, headful: true },
    "ten minutes in, nobody is still typing"
  );
  assert.deepEqual(killed, [4242, 4242]);
  assert.equal(lockPresent(dir), false);
  rmSync(dir, { recursive: true, force: true });

  // An owner with no `startedAt` (written by an older host) is never read as
  // abandoned — unknown age must not become a licence to kill a live window.
  dir = mk({ pid: 4242, headful: true });
  assert.equal(reclaimProfile(dir, { ...opts, now }).action, "busy");
  rmSync(dir, { recursive: true, force: true });

  dir = mk(null);
  assert.deepEqual(reclaimProfile(dir, opts), { action: "busy", pid: 4242, headful: null }, "not ours to judge");
  assert.equal(lockPresent(dir), true);
  rmSync(dir, { recursive: true, force: true });

  dir = mk({ pid: 4242, headful: false });
  assert.deepEqual(reclaimProfile(dir, { ...opts, alive: () => false }), { action: "cleared" }, "a dead pid is just stale");
  assert.equal(killed.length, 2, "nothing is killed for a dead pid");
  rmSync(dir, { recursive: true, force: true });
});

// Okta's session is a session-scoped cookie; Chrome drops those on a cold
// start, and the profile's own "restore" preference is reset by Chrome when
// written from outside (tracked pref, no MAC). So cookies are carried by hand:
// dumped on a completed login, set back before the next launch navigates.
test("carries cookies between launches in the shape the setter accepts", () => {
  const dumped = [
    { name: "sid", value: "s3cret", domain: "acme.okta.com", path: "/", secure: true, httpOnly: true, sameSite: "Lax", expires: -1, session: true, size: 9, priority: "Medium", sourceScheme: "Secure", sourcePort: 443 },
    { name: "DT", value: "dev", domain: "acme.okta.com", path: "/", secure: true, httpOnly: true, expires: 1.9e9, session: false, size: 5, priority: "Medium", sourceScheme: "Secure", sourcePort: 443 },
    { name: "", value: "x", domain: "nowhere" },
  ];
  assert.deepEqual(toCookieParams(dumped), [
    { name: "sid", value: "s3cret", domain: "acme.okta.com", path: "/", secure: true, httpOnly: true, sameSite: "Lax" },
    { name: "DT", value: "dev", domain: "acme.okta.com", path: "/", secure: true, httpOnly: true, expires: 1.9e9 },
  ], "session cookies carry with no expiry; getter-only fields are dropped; a nameless row is not a cookie");
});

// Chrome can die under a run — evicted by a headful sign-in taking the profile,
// or just crashed. The CDP client used to leave every in-flight call pending
// for ever when its socket closed, so the sweep never ended, its credential
// stayed marked in-flight, and no further attempt was ever made. This kills
// Chrome mid-run and insists the run comes back promptly, as a failure.
test("a browser that dies mid-run fails the run instead of hanging it", { skip: !chrome }, async () => {
  const profileDir = mkdtempSync(join(tmpdir(), "sb-sso-die-"));
  let opened = false;
  const t0 = Date.now();
  const run = approveInBrowser({
    url: "about:blank",
    profileDir,
    done: () => false,
    timeoutMs: 60_000,
    log: (line) => {
      if (line.includes("approval browser open")) opened = true;
    },
  });
  while (!opened && Date.now() - t0 < 20_000) await new Promise((r) => setTimeout(r, 100));
  assert.ok(opened, "the browser came up");
  execSync(`pkill -9 -f "user-data-dir=${profileDir}"`);
  const res = await run;
  assert.equal(res.ok, false);
  assert.ok(Date.now() - t0 < 30_000, `returned in ${Date.now() - t0}ms, not after the 60s budget`);
  // Retried for the same reason as the run below: a killed Chrome's profile.
  rmSync(profileDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
});

// ── the IdP wants a human ─────────────────────────────────────────────────
//
// With the IdP session alive, Okta's widget page loads, introspects and
// redirects back in about a second without drawing an input. A credential
// field that STAYS is the session being dead — and the clicker used to press
// the form's own "Sign in" on an empty username box and report `clicked "Sign
// in" but the login never completed`, for 90s, every minute, for ten hours.
test("a sign-in form that stays is reported as needing a human, unclicked, early", opts, async () => {
  const server = http.createServer((_req, res) => {
    res.writeHead(200, { "content-type": "text/html" });
    res.end(
      `<!doctype html><meta charset=utf-8><title>Acme - Sign In</title>
       <form><input name="identifier" autocomplete="username"><button>Sign in</button></form>`
    );
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const url = `http://127.0.0.1:${server.address().port}/`;
  const t0 = Date.now();
  try {
    const res = await approveInBrowser({
      url,
      profileDir: path.join(os.tmpdir(), `sso-browser-test-human-${process.pid}`),
      done: () => false,
      timeoutMs: 60_000,
    });
    assert.equal(res.ok, false);
    assert.equal(res.needsHuman, true);
    assert.deepEqual(res.clicked, [], "never press Sign in on an empty credential form");
    assert.match(res.detail, /asking for a sign-in/);
    assert.ok(Date.now() - t0 < 30_000, `gave up in ${Date.now() - t0}ms, not after the 60s budget`);
  } finally {
    server.close();
  }
});

// The keeper's hourly IdP warm has no CLI to wait on: `done` is handed the
// page and says "landed" from a few quiet polls on it. A landed run saves
// cookies — through `keepCookie`, which is how the vendor's own session cookie
// (an 8h AWS portal session that made every in-margin renewal mint a token
// dying with it) stays out of the jar while the IdP's is carried.
test("`done` sees the page, and a landed run keeps only the cookies asked for", opts, async () => {
  const server = http.createServer((_req, res) => {
    res.writeHead(200, {
      "content-type": "text/html",
      "set-cookie": ["idp_session=keep; Path=/", "vendor_session=drop; Path=/"],
    });
    res.end("<!doctype html><meta charset=utf-8><title>Dashboard</title><h1>My apps</h1>");
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const url = `http://127.0.0.1:${server.address().port}/`;
  const profileDir = mkdtempSync(join(tmpdir(), "sb-sso-warm-"));
  try {
    const res = await approveInBrowser({
      url,
      profileDir,
      done: (page) => !!page && !page.needsHuman && page.quiet >= 2 && page.href.startsWith(url),
      keepCookie: (c) => c.name === "idp_session",
      timeoutMs: 30_000,
    });
    assert.equal(res.ok, true, res.detail);
    const jar = readSavedCookies(profileDir);
    assert.deepEqual(jar.map((c) => c.name), ["idp_session"], "the vendor's cookie is not carried");
  } finally {
    server.close();
    // Retried: the Chrome this run just closed is still flushing its profile
    // (`Default/`) for a moment, and a bare rmSync then dies ENOTEMPTY — which
    // failed the whole gate once in a dozen runs, AFTER both assertions passed.
    rmSync(profileDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
  }
});
