#!/usr/bin/env node
// Regenerates the settings/presets golden fixtures by running the TypeScript host's OWN code over the
// corpus (corpus.mjs), read-only, against temp paths:
//
//   node internal/settings/testdata/gen/gen.mjs /path/to/StackBoard
//
// It never writes into the TypeScript checkout: jiti runs with its filesystem cache off, the settings
// file is a temp file (STACKBOARD_SETTINGS), HOME is a fixed fake path, and lib/presets.ts runs from
// a temp copy whose ./repos and ./extensions are stubs (the real ones open the database).
//
// Machine-derived values are pinned so Go can reproduce them: HOME=/home/tester, the host root (TS:
// process.cwd()) is rewritten to /srv/stackboard, the OS user's branch prefix to "tester", and PATH
// holds a python3 that imports anything (so the split command resolves to "python3").
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const SETTINGS_PKG = path.resolve(HERE, "..", "..");
const PRESETS_PKG = path.resolve(SETTINGS_PKG, "..", "presets");
const FAKE_HOME = "/home/tester";
const FAKE_ROOT = "/srv/stackboard";


if (process.argv[2] === "--child") {
  await child(process.argv[3]);
} else {
  parent(process.argv[2]);
}

function parent(tsRoot) {
  if (!tsRoot || !fs.existsSync(path.join(tsRoot, "lib", "settings.ts"))) {
    console.error("usage: gen.mjs /path/to/StackBoard (the TypeScript host checkout)");
    process.exit(2);
  }
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-settings-gen-"));
  const root = path.join(tmp, "root");
  const bin = path.join(tmp, "bin");
  fs.mkdirSync(root);
  fs.mkdirSync(bin);
  fs.writeFileSync(path.join(bin, "python3"), "#!/bin/sh\nexit 0\n", { mode: 0o755 });
  const env = {
    PATH: `${bin}:/usr/bin:/bin`,
    HOME: FAKE_HOME,
    STACKBOARD_SETTINGS: path.join(tmp, "state", "settings.json"),
    SB_GEN_TMP: tmp,
  };
  const r = spawnSync(process.execPath, [fileURLToPath(import.meta.url), "--child", path.resolve(tsRoot)], {
    cwd: root,
    env,
    encoding: "utf8",
    maxBuffer: 1 << 30,
  });
  if (r.status !== 0) {
    console.error(r.stderr);
    process.exit(1);
  }
  const { user, files } = JSON.parse(r.stdout);
  const realRoot = fs.realpathSync(root);
  for (const [rel, text] of Object.entries(files)) {
    let out = text.split(realRoot).join(FAKE_ROOT).split(root).join(FAKE_ROOT);
    // The OS user's name only ever reaches the defaults as the branch prefix.
    out = out.split(`"branch_prefix": "${user}"`).join(`"branch_prefix": "tester"`);
    out = out.split(`"branch_prefix":"${user}"`).join(`"branch_prefix":"tester"`);
    out = out.split(`\\"branch_prefix\\": \\"${user}\\"`).join(`\\"branch_prefix\\": \\"tester\\"`);
    out = out.split(`\\"branch_prefix\\":\\"${user}\\"`).join(`\\"branch_prefix\\":\\"tester\\"`);
    const dest = rel.startsWith("presets/") ? path.join(PRESETS_PKG, rel.slice(8)) : path.join(SETTINGS_PKG, rel);
    fs.mkdirSync(path.dirname(dest), { recursive: true });
    fs.writeFileSync(dest, out);
    console.log("wrote", path.relative(process.cwd(), dest));
  }
  fs.rmSync(tmp, { recursive: true, force: true });
}

async function child(tsRoot) {
  const tmp = process.env.SB_GEN_TMP;
  const file = process.env.STACKBOARD_SETTINGS;
  fs.mkdirSync(path.dirname(file), { recursive: true });
  const { createRequire } = await import("node:module");
  const require = createRequire(path.join(tsRoot, "package.json"));
  const { createJiti } = require("jiti");
  const jiti = createJiti(path.join(tsRoot, "lib") + "/", { fsCache: false, moduleCache: true });

  // presets.ts from a temp copy, beside stubs for the two modules that reach the database.
  const plib = path.join(tmp, "presetlib");
  fs.mkdirSync(plib);
  fs.copyFileSync(path.join(tsRoot, "lib", "presets.ts"), path.join(plib, "presets.ts"));
  fs.writeFileSync(path.join(plib, "settings.ts"), `export * from ${JSON.stringify(path.join(tsRoot, "lib", "settings.ts"))};\n`);
  fs.writeFileSync(
    path.join(plib, "extensions.ts"),
    `const calls: string[] = ((globalThis as any).__extCalls ??= []);
export function extensionPresets() { return (globalThis as any).__teamPresets ?? []; }
export function getExtension(id: string) { calls.push("get:" + id); return id.includes("/") ? undefined : { enabled: id !== "slack" }; }
export async function installExtension(entry: string) { calls.push("install:" + entry); return { enabled: false, manifest: { id: "installed-" + entry.split("/").pop() } }; }
export async function setExtensionEnabled(id: string, on: boolean) { calls.push("enable:" + id + ":" + on); }
`
  );
  fs.writeFileSync(
    path.join(plib, "repos.ts"),
    `export function addRepo() { throw new Error("stub"); }
export function setRepoColor() { throw new Error("stub"); }
export function repoIdentities() { return []; }
export function ownerRepoFromRemote() { return null; }
`
  );

  const S = await jiti.import(path.join(tsRoot, "lib", "settings.ts"));
  const A = await jiti.import(path.join(tsRoot, "lib", "agents.ts"));
  // The shipped review-bot allowlist names one organisation's bot; fixtures carry a placeholder. In
  // memory only — every builtin and migration reads this one array, so all outputs agree.
  A.PR_REVIEW_DEFAULTS.bot_allowlist.splice(0, Infinity, "review-bot");
  const C = await jiti.import(path.join(tsRoot, "lib", "api_v2", "schemas", "config.ts"));
  const P = await jiti.import(path.join(plib, "presets.ts"));
  const X = { calls: (globalThis.__extCalls ??= []) };
  const { GET_CASES, PATCH_CASES } = await import(path.join(path.dirname(fileURLToPath(import.meta.url)), "corpus.mjs"));
  const { TEAM_PRESET, APPLY_CASES } = await import(path.join(path.dirname(fileURLToPath(import.meta.url)), "presets_corpus.mjs"));

  const files = {};
  const pretty = (v) => JSON.stringify(v, null, 2);
  const issues = (err) => err.issues.map((i) => ({ path: i.path.map(String).join("."), message: i.message }));
  let clock = 1_700_000_000;
  const tick = () => new Promise((r) => setImmediate(r));
  // A fresh mtime per case: getSettings caches by (mtime, size).
  async function place(text) {
    if (text === null) {
      fs.rmSync(file, { force: true });
    } else {
      fs.writeFileSync(file, text);
      clock += 10;
      fs.utimesSync(file, clock, clock);
    }
    await tick();
  }
  const readBack = () => (fs.existsSync(file) ? fs.readFileSync(file, "utf8") : null);

  // DEFAULT_SETTINGS, with the machine-derived leaves blanked: Go fills them from its own Env.
  const defaults = S.getDefaultSettings();
  defaults.parent_dir = "";
  defaults.branch_prefix = "";
  defaults.asset_gen.image_command = "";
  defaults.asset_gen.split_command = "";
  defaults.notifications.fcm_service_account = "";
  files["defaults.json"] = pretty(defaults) + "\n";

  const defaultsText = pretty(S.getDefaultSettings());
  const getOut = [];
  for (const c of GET_CASES) {
    const text = c.text === "@DEFAULTS@" ? defaultsText : c.text !== undefined ? c.text : pretty(c.doc);
    await place(text);
    const row = { name: c.name, input: text };
    try {
      const s = S.getSettings();
      row.normalized = pretty(s);
      const w = C.settingsSchema.safeParse(s);
      if (w.success) row.wire = JSON.stringify(w.data);
      else row.wire_issues = issues(w.error);
    } catch (e) {
      row.error = true;
    }
    row.written = readBack();
    getOut.push(row);
  }
  files["testdata/golden_get.json"] = pretty(getOut) + "\n";

  const defaultsWire = C.settingsSchema.safeParse(S.getDefaultSettings());
  files["testdata/golden_defaults_wire.json"] = JSON.stringify(defaultsWire.data) + "\n";

  const patchOut = [];
  for (const c of PATCH_CASES) {
    const base = c.baseText !== undefined ? c.baseText : pretty(c.base);
    const bodyText = c.bodyText !== undefined ? c.bodyText : JSON.stringify(c.body);
    await place(base);
    const row = { name: c.name, base, body: bodyText };
    let parsed;
    if (!bodyText.trim()) parsed = {};
    else {
      try {
        parsed = JSON.parse(bodyText);
      } catch {
        row.status = 400;
        row.error = { code: "invalid_request", message: "request body is not valid JSON" };
      }
    }
    if (!row.status) {
      const p = C.updateSettingsBody.safeParse(parsed);
      if (!p.success) {
        row.status = 400;
        row.error = { code: "invalid_request", message: "request body failed validation", details: issues(p.error) };
      } else {
        const body = p.data;
        if (body.google) {
          delete body.google.refresh_token;
          delete body.google.account;
        }
        S.getSettings();
        const next = S.updateSettings(body);
        row.merged = pretty(next);
        const w = C.settingsSchema.safeParse(next);
        if (w.success) {
          row.status = 200;
          row.wire = JSON.stringify(w.data);
        } else {
          row.status = 500;
          row.wire_issues = issues(w.error);
        }
      }
    }
    row.written = readBack();
    patchOut.push(row);
  }
  files["testdata/golden_patch.json"] = pretty(patchOut) + "\n";

  globalThis.__teamPresets = [TEAM_PRESET];
  const applyOut = [];
  for (const c of APPLY_CASES) {
    const base = c.baseText !== undefined ? c.baseText : pretty(c.base);
    await place(base);
    const row = { name: c.name, base, preset: c.preset, applies: [] };
    for (let i = 0; i < (c.times ?? 1); i++) {
      X.calls.length = 0;
      const next = await P.applyPreset(c.preset);
      await tick();
      const w = C.settingsSchema.safeParse(next);
      row.applies.push({ merged: pretty(next), wire: w.success ? JSON.stringify(w.data) : null, calls: [...X.calls] });
      clock += 10;
      fs.utimesSync(file, clock, clock);
      await tick();
    }
    row.written = readBack();
    applyOut.push(row);
  }
  files["presets/testdata/golden_apply.json"] = pretty(applyOut) + "\n";
  files["presets/testdata/team_preset.json"] = pretty(TEAM_PRESET) + "\n";
  files["presets/testdata/standard_preset.json"] = pretty(P.PRESETS) + "\n";

  process.stdout.write(JSON.stringify({ user: os.userInfo().username.replace(/[^a-z0-9]/gi, "").toLowerCase(), files }));
}
