// agy runs Gemini only: its Claude and GPT models drain the subscription's shared
// Claude/GPT quota. A stored agy provider or launcher that still names one loses it.
import assert from "node:assert/strict";
import { after, before, it } from "node:test";
import { api, startHost, stopHost } from "./helpers/host.mjs";

const json = (method, payload) => ({ method, body: JSON.stringify(payload) });
const banned = (id) => /^(claude|gpt)/i.test(id);
let saved;

before(async () => {
  await startHost();
  saved = (await api("/api/v2/settings")).providers;
});
after(async () => {
  for (const n of ["sb-agy-sonnet", "sb-agy-gpt"]) await api(`/api/v2/launchers/${n}`, { method: "DELETE" }).catch(() => {});
  if (saved) await api("/api/v2/settings", json("PATCH", { providers: saved }));
  await stopHost();
});

it("the agy provider offers no Claude or GPT, even when the stored list or a launcher names one", async () => {
  const agy = saved.find((p) => p.type === "agy");
  assert.ok(!agy.models.some((m) => banned(m.id)), "the default agy provider offers Gemini only");

  const models = [
    ...agy.models,
    { name: "Claude Sonnet 4.6 (Thinking)", id: "claude-sonnet-4-6" },
    { name: "GPT-OSS 120B (Medium)", id: "gpt-oss-120b-medium" },
  ];
  await api("/api/v2/settings", json("PATCH", { providers: saved.map((p) => (p.id === agy.id ? { ...p, models } : p)) }));
  await api("/api/v2/launchers", json("POST", { name: "sb-agy-sonnet", provider: agy.id, cmd: "agy", model: "claude-sonnet-4-6" }));
  await api("/api/v2/launchers", json("POST", { name: "sb-agy-gpt", provider: agy.id, cmd: "agy", model: "gpt-oss-120b-medium" }));

  const s = await api("/api/v2/settings");
  assert.ok(!s.providers.find((p) => p.id === agy.id).models.some((m) => banned(m.id)));
  for (const n of ["sb-agy-sonnet", "sb-agy-gpt"]) assert.equal(s.launchers.find((l) => l.name === n).model, "gemini-3.8-flash-high");
});
