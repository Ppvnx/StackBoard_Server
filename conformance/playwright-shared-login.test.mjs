/**
 * Shared browser login for agents' Playwright MCP sessions
 * (lib/playwright_login.mjs + scripts/playwright-shared-login.cjs).
 *
 * Pinned because both halves fail SILENTLY: a seed that is not injected just
 * means Okta asks again (the behaviour this replaced), and a write-back that
 * replaces instead of merging drops a login another session made in between.
 */
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { existsSync, mkdtempSync, readFileSync, statSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";
import { playwrightSharedLoginEnv, playwrightStateFile } from "../lib/playwright_login.mjs";

const dir = mkdtempSync(join(tmpdir(), "sb-pw-login-"));
const file = join(dir, "state.json");
// The hook reads the MCP's own env var at load time, exactly as it does in the MCP process.
process.env.PLAYWRIGHT_MCP_STORAGE_STATE = file;
const hook = createRequire(import.meta.url)("../scripts/playwright-shared-login.cjs");

const cookie = (name, domain, extra = {}) => ({
  name, value: name, domain, path: "/", expires: -1, httpOnly: true, secure: true, sameSite: "Lax", ...extra,
});
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const names = () => JSON.parse(readFileSync(file, "utf8")).cookies.map((c) => c.name);

describe("playwright shared login — the seed", () => {
  it("lives beside the database, so a test host never touches the real login", () => {
    assert.equal(playwrightStateFile({ STACKBOARD_DB: "/x/db.sqlite" }), join("/x", "playwright-storage-state.json"));
    assert.equal(playwrightStateFile({}, "/home/u"), join("/home/u", ".stackboard", "playwright-storage-state.json"));
    assert.equal(playwrightStateFile({ STACKBOARD_PLAYWRIGHT_STATE: "/elsewhere.json" }), "/elsewhere.json");
  });

  it("injects isolated + seed + hook, creating an empty 0600 seed on first use", () => {
    const f = join(dir, "nested", "fresh.json");
    assert.deepEqual(playwrightSharedLoginEnv({ args: [] }, "/root", f), {
      PLAYWRIGHT_MCP_ISOLATED: "1",
      PLAYWRIGHT_MCP_STORAGE_STATE: f,
      PLAYWRIGHT_MCP_INIT_PAGE: join("/root", "scripts", "playwright-shared-login.cjs"),
    });
    assert.deepEqual(JSON.parse(readFileSync(f, "utf8")), { cookies: [], origins: [] });
    if (process.platform !== "win32") assert.equal(statSync(f).mode & 0o777, 0o600);
  });

  it("leaves a user who steers the profile themselves alone", () => {
    for (const args of [
      ["--user-data-dir", "/p"], ["--user-data-dir=/p"], ["--cdp-endpoint", "http://x"], ["--extension"],
      ["--isolated"], ["--storage-state", "s.json"], ["--config", "c.json"], ["--init-page", "mine.js"],
    ]) {
      assert.equal(playwrightSharedLoginEnv({ args }, "/root", file), null, args.join(" "));
    }
    assert.equal(playwrightSharedLoginEnv({ env: { PLAYWRIGHT_MCP_USER_DATA_DIR: "/p" } }, "/root", file), null);
    // Ordinary args/env — a browser channel, a viewport, a secret — are not steering the profile.
    // (its own seed file — the write-back tests below start from no file at all)
    assert.notEqual(
      playwrightSharedLoginEnv({ args: ["--headless", "--browser", "chrome", "--configure-nothing"], env: { FOO: "1" } }, "/root", join(dir, "guard.json")),
      null
    );
  });
});

describe("playwright shared login — the write-back", () => {
  it("merges: a login from one session joins, not replaces, another's", () => {
    const now = 1_800_000_000_000;
    const existing = {
      cookies: [cookie("sid", "okta.example.com"), cookie("old", "app.example.com", { expires: now / 1000 - 1 })],
      origins: [{ origin: "https://app.example.com", localStorage: [{ name: "a", value: "1" }] }],
    };
    const fresh = {
      cookies: [cookie("sid", "okta.example.com", { value: "renewed" }), cookie("jira", "jira.example.com")],
      origins: [
        { origin: "https://app.example.com", localStorage: [{ name: "b", value: "2" }] },
        { origin: "https://jira.example.com", localStorage: [] },
      ],
    };
    const merged = hook.mergeStorageState(existing, fresh, now);
    // same key overwritten in place, expired dropped, the other session's addition kept
    assert.deepEqual(merged.cookies.map((c) => [c.name, c.value]), [["sid", "renewed"], ["jira", "jira"]]);
    // localStorage is replaced PER ORIGIN, not merged key by key
    assert.deepEqual(merged.origins.map((o) => [o.origin, o.localStorage.map((e) => e.name)]), [
      ["https://app.example.com", ["b"]],
      ["https://jira.example.com", []],
    ]);
  });

  it("writes the merged state after a navigation settles, atomically", async () => {
    const page = new EventEmitter();
    const state = { cookies: [cookie("sid", "okta.example.com")], origins: [] };
    page.context = () => ({ storageState: async () => state });
    page.mainFrame = () => "main";
    await hook.default({ page });
    assert.ok(!existsSync(file), "nothing written before a navigation");
    page.emit("load");
    await sleep(1500);
    assert.deepEqual(names(), ["sid"]);
    // A second session, seeded from that file, logs into something else.
    state.cookies = [cookie("sid", "okta.example.com"), cookie("jira", "jira.example.com")];
    page.emit("framenavigated", "main");
    page.emit("framenavigated", "iframe"); // a sub-frame's navigation does not count
    await sleep(1500);
    assert.deepEqual(names(), ["sid", "jira"]);
    assert.ok(!existsSync(`${file}.${process.pid}.tmp`), "tmp renamed away");
  });

  it("a closing context is not an error", async () => {
    const page = new EventEmitter();
    page.context = () => ({ storageState: async () => { throw new Error("Target closed"); } });
    page.mainFrame = () => "main";
    await hook.default({ page });
    page.emit("close");
    await sleep(50);
    assert.deepEqual(names(), ["sid", "jira"], "file untouched");
  });
});
