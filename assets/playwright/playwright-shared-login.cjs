/**
 * @playwright/mcp `--init-page` hook — the WRITE half of the shared browser
 * login (the READ half, and the why, is lib/playwright_login.mjs).
 *
 * StackBoard launches every agent's Playwright MCP `--isolated` — an in-memory
 * profile, so two sessions never share a window or a cookie jar — and seeds
 * that profile from ONE storage-state file (`PLAYWRIGHT_MCP_STORAGE_STATE`).
 * The MCP runs this hook inside its own process for every page it opens; it
 * writes the context's cookies + localStorage BACK into that file whenever a
 * navigation settles, so an Okta login done by hand in one agent's window is
 * already in place for every agent launched after it.
 *
 * MERGED, never replaced: a session's state is the file it was seeded from
 * plus what that session added, so last-writer-wins would drop a login another
 * session made in the meantime (cookies keyed domain+path+name, localStorage
 * replaced per origin, expired cookies fall out). A merge cannot express a
 * logout — fine: an Okta sign-out kills the server session, and the stale
 * cookie just fails and gets replaced by the next login. Written tmp+rename
 * because a sibling MCP may be reading the file as its seed at that moment.
 *
 * Must never throw — the MCP reports a throwing init page as a broken tab. And
 * it is a FUNCTION carrying its exports as properties because the two MCP
 * generations load it differently: 0.0.70 `import()`s it (default = the whole
 * module.exports), 0.0.8x `require()`s it (default = module.exports.default).
 */
"use strict";
const fs = require("node:fs");

const FILE = process.env.PLAYWRIGHT_MCP_STORAGE_STATE;
const EMPTY = { cookies: [], origins: [] };

function mergeStorageState(existing, fresh, now = Date.now()) {
  const key = (c) => `${c.domain}\t${c.path}\t${c.name}`;
  const cookies = new Map();
  for (const c of [...(existing.cookies ?? []), ...(fresh.cookies ?? [])]) cookies.set(key(c), c);
  const origins = new Map();
  for (const o of [...(existing.origins ?? []), ...(fresh.origins ?? [])]) origins.set(o.origin, o);
  return {
    cookies: [...cookies.values()].filter((c) => !(c.expires > 0 && c.expires * 1000 < now)),
    origins: [...origins.values()],
  };
}

function readState() {
  try {
    return JSON.parse(fs.readFileSync(FILE, "utf8"));
  } catch {
    return EMPTY;
  }
}

async function save(context) {
  let fresh;
  try {
    fresh = await context.storageState();
  } catch {
    return; // the context is closing — nothing left to read
  }
  const tmp = `${FILE}.${process.pid}.tmp`;
  fs.writeFileSync(tmp, JSON.stringify(mergeStorageState(readState(), fresh), null, 2), { mode: 0o600 });
  fs.renameSync(tmp, FILE);
}

// One debounce per MCP process: in isolated mode a process holds one context.
let timer;
async function hook(arg) {
  const page = arg && arg.page ? arg.page : arg;
  if (!FILE || !page) return;
  const flush = () => save(page.context()).catch(() => {});
  const schedule = () => {
    clearTimeout(timer);
    timer = setTimeout(flush, 1000);
  };
  page.on("load", schedule);
  page.on("framenavigated", (frame) => frame === page.mainFrame() && schedule());
  page.on("close", () => {
    clearTimeout(timer);
    flush();
  });
}

module.exports = hook;
module.exports.default = hook;
module.exports.mergeStorageState = mergeStorageState;
