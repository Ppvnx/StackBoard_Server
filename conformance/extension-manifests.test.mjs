/**
 * The bundled extensions' manifests, pinned statically — no host.
 *
 * A bundled manifest's `owns` lists are STRINGS naming compiled-in seams
 * (`builtin:*` cron keys, probe ids, MCP tool names, Settings sections, nav
 * routes). A renamed job or tool would silently leave the manifest pointing
 * at nothing, and the on/off switch would stop withdrawing it. This reads the
 * sources the names come from and fails on any name that is not there.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { OUTBOUND_GUARDS } from "../lib/outbound_guard.ts";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (p) => fs.readFileSync(path.join(REPO, p), "utf8");

const manifests = fs
  .readdirSync(path.join(REPO, "extensions"))
  .map((id) => ({ id, ...JSON.parse(read(`extensions/${id}/stackboard-extension.json`)) }));

describe("bundled extension manifests", () => {
  it("exist for the fifteen bundled extensions, each named for its directory", () => {
    assert.deepEqual(
      manifests.map((m) => m.id).sort(),
      ["agy", "claude", "claude-platform", "codex", "colab", "forced-break", "google", "google-ai-studio", "google-flow", "google-meet", "grafana", "jira", "langfuse", "pi", "slack"]
    );
    for (const m of manifests) assert.equal(m.id, path.basename(path.dirname(`extensions/${m.id}/x`)));
  });

  // An extension switch withdraws CODE. A setup preset is a settings payload and
  // `settings.setup.preset` is already its opt-in, so owning one gave two
  // controls over one outcome — and left the extension gating no code of its own.
  it("own no setup preset — configuration belongs to lib/presets.ts, not to a switch", () => {
    for (const m of manifests) {
      assert.equal(m.owns.presets, undefined, `${m.id} must not own setup presets`);
    }
    assert.ok(!read("lib/extensions.ts").includes("presetEnabled"), "no preset gate survives in lib/extensions.ts");
  });

  // Every bundled extension must withdraw something REAL, or it is a settings
  // payload wearing a switch.
  it("each withdraw at least one compiled-in seam or page", () => {
    for (const m of manifests) {
      const owned = Object.values(m.owns).flat().length + m.pages.length;
      assert.ok(owned > 0, `${m.id} owns nothing — it is settings, not an extension`);
    }
  });

  it("carry no `main` — their code is compiled into the host", () => {
    for (const m of manifests) assert.equal(m.main, undefined, `${m.id} has no main`);
  });

  it("own cron keys that lib/cron.ts declares", () => {
    const cron = read("lib/cron.ts");
    for (const m of manifests) {
      for (const key of m.owns.jobs) {
        assert.ok(cron.includes(`key: "${key}"`), `${m.id} owns ${key}, which lib/cron.ts declares`);
      }
    }
  });

  it("own probe ids that lib/status_checks.ts declares", () => {
    const checks = read("lib/status_checks.ts");
    for (const m of manifests) {
      for (const id of m.owns.checks) {
        // An id carrying a `:` (the per-provider SSO rows) can only be a
        // QUOTED object key, so both spellings count as a declaration.
        const declared = (src) => src.includes(`${id}: check`) || src.includes(`"${id}": check`);
        assert.ok(
          declared(checks) || declared(read("lib/presets.ts")),
          `${m.id} owns probe ${id}, which lib/status_checks.ts or lib/presets.ts declares`
        );
      }
    }
  });

  // A harness extension's switch is `harnessEnabled(kind)` = extensionEnabled(kind)
  // (lib/settings.ts), so the id IS the kind: a harness owned under any other
  // id would be gated by a switch nobody can find.
  it("own harnesses that lib/settings.ts AgentKind declares, each under its own id", () => {
    const settings = read("lib/settings.ts");
    const kinds = /export type AgentKind = ([^;]+);/.exec(settings)[1].match(/"([a-z]+)"/g).map((s) => s.slice(1, -1));
    const owned = manifests.flatMap((m) => (m.owns.harnesses ?? []).map((h) => ({ id: m.id, h })));
    for (const { id, h } of owned) {
      assert.ok(kinds.includes(h), `${id} owns harness ${h}, which AgentKind declares`);
      assert.equal(h, id, `harness ${h} is owned by the extension named ${h}`);
    }
    assert.deepEqual(owned.map((o) => o.h).sort(), [...kinds].sort(), "every AgentKind is a harness extension");
  });

  // Setup passes once ANY harness works, so a fresh install must already carry a
  // launcher for each — a Codex-only user once passed the check and then had no
  // launcher that could start a task. Read statically (no host): the provider
  // types the default launchers point at, mapped through launcherKind's rule.
  it("a default install has a launcher for every harness", () => {
    const src = read("lib/settings.ts");
    const defaults = src.slice(src.indexOf("const DEFAULT_SETTINGS: Settings = {"));
    const block = (start, end) => defaults.slice(defaults.indexOf(start), defaults.indexOf(end));
    const provType = Object.fromEntries(
      [...block("providers: [", "launchers: [").matchAll(/id: "([^"]+)",\s*label: "[^"]*",\s*type: "([^"]+)"/g)].map(
        (m) => [m[1], m[2]]
      )
    );
    const kindOf = { "claude-code": "claude", codex: "codex", agy: "agy", pi: "pi" };
    const covered = new Set(
      [...block("launchers: [", "default_launcher:").matchAll(/provider: "([^"]+)"/g)]
        .map((m) => kindOf[provType[m[1]]])
        .filter(Boolean)
    );
    const harnesses = manifests.flatMap((m) => m.owns.harnesses ?? []);
    for (const h of harnesses) assert.ok(covered.has(h), `no default launcher runs the ${h} harness`);
  });

  // Off, an extension's agents, flows, triggers and routes are not there at
  // all (the Agents page's lists, `route()`'s 404) — a renamed one would stay.
  it("own agents, flows and triggers lib/agents.ts declares, and /api/v2 routes that exist", () => {
    const agents = read("lib/agents.ts");
    for (const m of manifests) {
      for (const id of [...(m.owns.agents ?? []), ...(m.owns.flows ?? [])]) {
        assert.ok(agents.includes(`id: "${id}"`), `${m.id} owns ${id}, a builtin in lib/agents.ts`);
      }
      for (const ev of m.owns.flow_events ?? []) {
        assert.ok(agents.includes(`event: "${ev}"`), `${m.id} owns trigger ${ev} in FLOW_EVENTS`);
      }
      for (const prefix of m.owns.api ?? []) {
        assert.match(prefix, /^\/api\/v2\//, `${m.id}'s owned route ${prefix} is under /api/v2`);
        const dir = path.join("app", ...prefix.split("/").filter(Boolean).map((seg) => (seg === "*" ? "[id]" : seg)));
        assert.ok(fs.existsSync(path.join(REPO, dir)), `${m.id} owns ${prefix}, which is ${dir}`);
      }
    }
  });

  it("own MCP tools the agent-state server registers through `tool()`", () => {
    const server = read("mcp-servers/agent-state/server.mjs");
    for (const m of manifests) {
      for (const name of m.owns.mcp_tools) {
        assert.match(
          server,
          new RegExp(`\\n\\s*tool\\(\\n\\s+"${name}",`),
          `${m.id} owns ${name}, registered via tool() so a disabled extension can withdraw it`
        );
      }
    }
  });

  // Off, an extension's queue tool is withdrawn, so the shell deny naming it
  // must go too — off looks never built (lib/outbound_guard `OUTBOUND_GUARDS`).
  it("own guards lib/outbound_guard declares, each with the queue tool its deny names", () => {
    const owners = new Map();
    for (const m of manifests) {
      for (const g of m.owns.guards ?? []) {
        assert.ok(Object.hasOwn(OUTBOUND_GUARDS, g), `${m.id} owns guard ${g}, which OUTBOUND_GUARDS declares`);
        assert.ok(m.owns.mcp_tools.includes(OUTBOUND_GUARDS[g]), `${m.id} owns ${OUTBOUND_GUARDS[g]}, the tool guard ${g} names`);
        assert.ok(!owners.has(g), `guard ${g} is owned by ${owners.get(g)} and ${m.id}`);
        owners.set(g, m.id);
      }
    }
    assert.deepEqual([...owners.keys()].sort(), Object.keys(OUTBOUND_GUARDS).sort(), "every guard has a switch");
  });

  // A `setup` step's action is a host API call, which is the whole point: a
  // bundled extension has no `main` to register a page with, so without it the
  // only way to say "do this first" was a CLI command in a notification — and
  // nobody installing an extension should have to open a terminal.
  it("declare a first-run step whose action is a real host route", () => {
    for (const m of manifests) {
      if (!m.setup) continue;
      assert.ok(m.setup.title, `${m.id}'s setup needs a title`);
      assert.equal(typeof m.setup.version, "number", `${m.id}'s setup needs a version to re-raise on`);
      const action = m.setup.action;
      if (!action) continue;
      assert.ok(action.path.startsWith("/api/v2/"), `${m.id}'s setup action is a host path`);
      // `/api/v2/x/y` → app/api/v2/x/y/route.ts. An extension's own route
      // (`/api/v2/extensions/<id>/routes/...`) is served by a catch-all, so
      // only a bundled one's path can be checked against a file.
      if (action.path.startsWith("/api/v2/extensions/")) continue;
      const file = path.join(REPO, "app", action.path.replace(/^\//, ""), "route.ts");
      assert.ok(fs.existsSync(file), `${m.id}'s setup action ${action.path} has a route (${file})`);
      assert.match(read(path.relative(REPO, file)), new RegExp(`export const ${action.method} =`));
    }
  });

  // `setup.verify` is what the Extensions card warns on — the probes that say
  // whether the STEP still holds, as opposed to every probe the extension
  // owns. (Acme's, now an installed extension, names its Okta probe
  // alone: AWS SSO and StrongDM are the keeper's to renew off that session
  // and stay red for a minute after a sign-in, so a card watching them asked
  // for a sign-in that had just happened.) An id here that is not also OWNED would be a card warning about
  // a probe the switch does not withdraw.
  it("verify their setup step with probes they own", () => {
    for (const m of manifests) {
      for (const id of m.setup?.verify ?? []) {
        assert.ok(
          m.owns.checks.includes(id),
          `${m.id}'s setup verifies on probe ${id}, which it must also own`
        );
      }
    }
  });

  it("own Settings sections the settings schema declares, and routes the client's nav table has", () => {
    const schema = read("lib/api_v2/schemas/config.ts");
    const nav = read("flutter_client/lib/shell/nav.dart");
    const harnessTab = read("flutter_client/lib/screens/settings/harness_tab.dart");
    for (const m of manifests) {
      for (const section of m.owns.settings_sections) {
        // A harness's own Settings › Harness sub-tab counts too: Claude's edits
        // fields of shared groups (`terminal`, `token_saving`), so it has no group.
        if (m.owns.harnesses?.includes(section) && harnessTab.includes(`(id: '${section}',`)) continue;
        assert.match(schema, new RegExp(`^\\s+${section}: configGroup,`, "m"), `${m.id} owns settings.${section}`);
      }
      for (const page of m.pages) {
        assert.ok(page.route, `${m.id}'s page ${page.id} names a native route`);
        // A page, or a page that became a tab (`movedPages`) — the Tools tabs.
        assert.ok(
          nav.includes(`NavPage('${page.route}'`) || nav.includes(`'${page.route}': '/`),
          `${m.id}'s route ${page.route} is in nav.dart`,
        );
      }
    }
  });
});
