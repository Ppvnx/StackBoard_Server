// Launcher ROLES: an agent declares what kind of call it makes, and one
// setting decides what that kind runs on.
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { api, startHost, stopHost } from "../helpers/host.mjs";

let host;
before(async () => { host = await startHost(); });
after(async () => { await stopHost(host); });

const agents = async () => (await api("/api/v2/agents")).items;
const byId = (rows, id) => rows.find((a) => a.id === id);

describe("launcher roles", () => {
  it("ships the four defaults", async () => {
    const cfg = await api("/api/v2/settings");
    assert.deepEqual(Object.keys(cfg.launcher_roles).sort(), [
      "interactive_hard", "interactive_medium", "oneshot_easy", "oneshot_medium",
    ]);
  });

  it("resolves an agent's launcher from its role, not from source", async () => {
    const rows = await agents();
    const cfg = await api("/api/v2/settings");
    // The planning agents all declare the same role, so they all move together.
    for (const id of ["discovery", "reviewer", "designer", "planner"]) {
      assert.equal(byId(rows, id).launcher_role, "interactive_hard", id);
      assert.equal(byId(rows, id).launcher_name, cfg.launcher_roles.interactive_hard, id);
    }
    assert.equal(byId(rows, "groomer").launcher_name, cfg.launcher_roles.oneshot_medium);
    assert.equal(byId(rows, "slack_title").launcher_name, cfg.launcher_roles.oneshot_easy);
  });

  it("moves every agent of a role when the role moves — the whole point", async () => {
    const before = await agents();
    const pinned = byId(before, "planner").launcher_name;
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ launcher_roles: { interactive_hard: "anthropic-sonnet" } }),
    });
    const after = await agents();
    for (const id of ["discovery", "reviewer", "designer", "planner"]) {
      assert.equal(byId(after, id).launcher_name, "anthropic-sonnet", id);
    }
    // …and nothing else moved.
    assert.equal(byId(after, "groomer").launcher_name, byId(before, "groomer").launcher_name);
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({ launcher_roles: { interactive_hard: pinned } }),
    });
  });

  it("lets an explicit pin beat the role", async () => {
    await api("/api/v2/settings", {
      method: "PATCH",
      // A stored override fully replaces the builtin, so it carries the whole
      // agent — which is exactly the shape that must still beat the role.
      body: JSON.stringify({
        agents: [
          {
            id: "groomer",
            name: "Groomer",
            enabled: true,
            mode: "oneshot",
            launcher_name: "anthropic-sonnet",
            launcher_role: "oneshot_medium",
            system_prompt: "x",
          },
        ],
      }),
    });
    assert.equal(byId(await agents(), "groomer").launcher_name, "anthropic-sonnet");
    await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ agents: [] }) });
  });

  it("heals a builtin's role that a client round-tripped as null", async () => {
    // The wire carries `launcher_role` total and nullable, so an Agents tab
    // saved before roles existed wrote null on every builtin — and null read
    // as "no role" sent slack_link to the first API launcher in the list.
    await api("/api/v2/settings", {
      method: "PATCH",
      body: JSON.stringify({
        agents: [
          {
            id: "slack_link",
            name: "Slack: AI link task",
            enabled: true,
            mode: "oneshot",
            launcher_name: "",
            launcher_role: null,
            system_prompt: "x",
          },
        ],
      }),
    });
    const cfg = await api("/api/v2/settings");
    const row = byId(await agents(), "slack_link");
    assert.equal(row.launcher_role, "oneshot_easy", "the builtin's role is the code's");
    assert.equal(row.launcher_name, cfg.launcher_roles.oneshot_easy);
    await api("/api/v2/settings", { method: "PATCH", body: JSON.stringify({ agents: [] }) });
  });

  it("keeps no duplicate of the api-sonnet contract launcher", async () => {
    const { items } = await api("/api/v2/launchers");
    const names = items.map((l) => l.name);
    assert.ok(names.includes("api-sonnet"), "the contract name survives");
    assert.ok(!names.includes("bifrost-sonnet-api"), "its identical twin does not");
  });

  it("points the interactive roles at CLI launchers and the one-shot roles at API ones", async () => {
    const cfg = await api("/api/v2/settings");
    const { items } = await api("/api/v2/launchers");
    const find = (n) => items.find((l) => l.name === n);
    const execType = (l) =>
      l.waterfall?.length
        ? execType(find(l.waterfall[0]))
        : cfg.providers.find((p) => p.id === l.provider)?.type;
    // A one-shot on a CLI launcher cold-boots `claude -p` and hangs past any
    // one-shot budget — the whole reason the two halves are separate roles.
    for (const k of ["oneshot_easy", "oneshot_medium"]) {
      const t = execType(find(cfg.launcher_roles[k]));
      assert.ok(["anthropic-api", "openai-api"].includes(t), `${k} is ${t}, must be API-typed`);
    }
    for (const k of ["interactive_medium", "interactive_hard"]) {
      const t = execType(find(cfg.launcher_roles[k]));
      assert.ok(["claude-code", "codex"].includes(t), `${k} is ${t}, must be CLI-typed`);
    }
  });
});
