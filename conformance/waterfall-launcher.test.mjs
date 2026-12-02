/**
 * The Waterfall launcher: an alias that spawns the first member whose Claude
 * subscription seat still has 5-hour session usage left.
 *
 * Over the live host, which re-implements nothing: the member list round-trips
 * the settings parse, and a task pinned to the alias presents a CONCRETE member
 * in `launcher_resolved` — which is what makes the client's swap overlay (and
 * the spawn-time `last_launched_with` gate) fire exactly as a manual re-pin
 * does. The alias there would leave a swap pending forever.
 *
 * The exhaustion half cannot be driven over HTTP: the seat reading comes from
 * the usage snapshot cached in the SERVER's `globalThis` (an OAuth call to
 * build, no write hook to fake) — and the harness host DOES populate it, off
 * the developer's REAL account, because the poller's cron loop runs there too.
 * So nothing here may assert on a subscription seat's budget — twice over. The
 * reading is the developer's real account (the first ordering test went red the
 * moment `default` hit session=100%), AND whether a snapshot exists at all is a
 * race against the usage cron's first tick on this host, so the same assertion
 * failed in BOTH directions on two consecutive runs. What this file pins over
 * HTTP is therefore only what is account-independent: order ends on a member
 * that has budget (the seatless one), and a nested alias is skipped. The two
 * seat rules are pinned as source, the same way `launcher-auth.test.mjs` pins
 * `stackboardLauncherEnv`.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { api, startHost, stopHost } from "./helpers/host.mjs";
import { seedTask } from "./helpers/seed.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const SETTINGS_SRC = fs.readFileSync(path.join(ROOT, "lib/settings.ts"), "utf8");

const json = (method, payload) => ({
  method,
  ...(payload === undefined ? {} : { body: JSON.stringify(payload) }),
});

/** `claude-sub` style: a claude-code provider with no own token → "default" seat. */
const SEAT_PROVIDER = "sb-wf-seat";
const API_PROVIDER = "sb-wf-api";
const SEAT_LAUNCHER = "sb-wf-subscription";
const API_LAUNCHER = "sb-wf-gateway";
const ALIAS = "sb-wf-alias";
const NESTED = "sb-wf-nested";

let savedProviders;

describe("waterfall launcher", () => {
  before(async () => {
    await startHost();
    const settings = await api("/api/v2/settings");
    savedProviders = settings.providers;
    await api(
      "/api/v2/settings",
      json("PATCH", {
        providers: [
          ...savedProviders,
          // No CLAUDE_CODE_OAUTH_TOKEN → this provider bills the keychain
          // "default" seat, exactly like the real claude-sub provider.
          { id: SEAT_PROVIDER, label: "WF seat", type: "claude-code", env: {} },
          {
            id: API_PROVIDER,
            label: "WF gateway",
            type: "claude-code",
            env: { ANTHROPIC_BASE_URL: "https://example.invalid", ANTHROPIC_API_KEY: "x" },
          },
        ],
      })
    );
    await api("/api/v2/launchers", json("POST", { name: SEAT_LAUNCHER, provider: SEAT_PROVIDER, cmd: "claude" }));
    await api("/api/v2/launchers", json("POST", { name: API_LAUNCHER, provider: API_PROVIDER, cmd: "claude" }));
  });

  after(async () => {
    for (const name of [ALIAS, NESTED, SEAT_LAUNCHER, API_LAUNCHER]) {
      await api(`/api/v2/launchers/${name}`, json("DELETE")).catch(() => {});
    }
    if (savedProviders) await api("/api/v2/settings", json("PATCH", { providers: savedProviders }));
    await stopHost();
  });

  it("round-trips the ordered member list, and carries NO provider of its own", async () => {
    // Sent with no `provider` at all: an alias carries no credential, which is
    // why it is the fifth entry in the client's provider dropdown rather than a
    // toggle beside one. `provider` is optional for a waterfall alone.
    const created = await api(
      "/api/v2/launchers",
      json("POST", { name: ALIAS, waterfall: [SEAT_LAUNCHER, API_LAUNCHER] })
    );
    assert.deepEqual(created.waterfall, [SEAT_LAUNCHER, API_LAUNCHER]);
    const read = await api(`/api/v2/launchers/${ALIAS}`);
    assert.deepEqual(
      read.waterfall,
      [SEAT_LAUNCHER, API_LAUNCHER],
      "the member list did not survive the settings parse"
    );
    assert.equal(
      read.provider,
      undefined,
      "getSettings() force-filled a provider onto an alias — that is the dead credential picker"
    );
  });

  it("drops a provider sent WITH a waterfall rather than keeping a dead one", async () => {
    const name = `${ALIAS}-converted`;
    await api("/api/v2/launchers", json("POST", { name, provider: SEAT_PROVIDER, cmd: "claude" }));
    // Turning a provider launcher INTO an alias, the way picking "Waterfall" in
    // the dropdown does: the provider it had must not ride along.
    await api(`/api/v2/launchers/${name}`, json("PATCH", { waterfall: [API_LAUNCHER] }));
    const read = await api(`/api/v2/launchers/${name}`);
    assert.deepEqual(read.waterfall, [API_LAUNCHER]);
    assert.equal(read.provider, undefined, "the stale provider survived the conversion to an alias");
    await api(`/api/v2/launchers/${name}`, json("DELETE")).catch(() => {});
  });

  it("resolves a pinned alias to its first member, never to itself", async () => {
    // Order is asserted with the API member FIRST on purpose. It is seatless, so
    // it always has budget and the walk must stop on it whatever the real
    // account reads — pinning ORDER without depending on the developer's seats.
    await api(
      `/api/v2/launchers/${ALIAS}`,
      json("PATCH", { waterfall: [API_LAUNCHER, SEAT_LAUNCHER] })
    );
    const task = await seedTask({ title: "sb-wf fixture" });
    const pinned = await api(`/api/v2/tasks/${task.id}`, json("PATCH", { launcher_name: ALIAS }));
    assert.equal(pinned.launcher_name, ALIAS, "the pin stays the alias — that is what fails over");
    assert.notEqual(
      pinned.launcher_resolved,
      ALIAS,
      "launcher_resolved must name a member; the alias would strand the swap overlay"
    );
    assert.equal(
      pinned.launcher_resolved,
      API_LAUNCHER,
      "a member with budget must end the walk at its own position, not fall through"
    );
    await api(`/api/v2/tasks/${task.id}`, json("DELETE")).catch(() => {});
  });

  it("skips a member that is itself a waterfall, and walks on to the next", async () => {
    // The one-level-deep rule, and the only FALLTHROUGH this suite can force
    // deterministically: skipping for seat exhaustion depends on the real
    // account AND on whether the usage cron has fired yet on this host (both
    // orders were observed), so the direction of a seat-driven handoff is
    // pinned as source below, not over HTTP.
    await api("/api/v2/launchers", json("POST", { name: NESTED, provider: SEAT_PROVIDER, waterfall: [SEAT_LAUNCHER] }));
    await api(`/api/v2/launchers/${ALIAS}`, json("PATCH", { waterfall: [NESTED, API_LAUNCHER] }));
    const task = await seedTask({ title: "sb-wf nested" });
    const pinned = await api(`/api/v2/tasks/${task.id}`, json("PATCH", { launcher_name: ALIAS }));
    assert.equal(
      pinned.launcher_resolved,
      API_LAUNCHER,
      "a nested alias must be skipped, not spawned and not followed"
    );
    await api(`/api/v2/tasks/${task.id}`, json("DELETE")).catch(() => {});
  });

  // ── the two rules the harness host cannot exercise ──────────────────────

  it("treats an api-keyed provider as seatless, whatever CLI it drives", () => {
    // The bug this pins: a Bifrost launcher is `claude-code` TYPED (it runs the
    // same CLI) but authenticates with ANTHROPIC_API_KEY and has no 5-hour
    // window. Keying seat-ownership on `type` made the gateway member look
    // subscription-backed, so the waterfall would fail over off the API tail —
    // the exact member that is supposed to end the walk. The CREDENTIAL decides.
    const fn = SETTINGS_SRC.slice(
      SETTINGS_SRC.indexOf("function launcherSeatId("),
      SETTINGS_SRC.indexOf("export function waterfallMembers(")
    );
    assert.ok(fn.includes("function launcherSeatId("), "launcherSeatId moved");
    assert.match(fn, /ANTHROPIC_API_KEY[\s\S]*return null/, "an api-key credential must read as seatless");
    assert.match(fn, /CLAUDE_CODE_OAUTH_TOKEN[\s\S]*provider:/, "an own OAuth token is its own seat");
    assert.match(fn, /return "default"/, "no own token ⇒ the keychain 'default' seat");
  });

  it("comes BACK when the window resets — nothing pins the failover down", () => {
    // Failover is only half the feature: when the 5-hour window refreshes the
    // session must return to the subscription member on its own. Three things
    // have to hold for that, and all three are "don't write", which is why they
    // are pinned as source — the direction a seat moves is the developer's real
    // account and cannot be forced over HTTP.
    const swap = fs.readFileSync(path.join(ROOT, "lib/launcher_swap.ts"), "utf8");
    // 1) The announcer compares and re-announces in BOTH directions, and writes
    //    nothing. A one-way `exhausted?` check, or a setTaskLauncher here, would
    //    make the move permanent.
    const announce = swap.slice(swap.indexOf("export function announceWaterfallMoves("));
    assert.match(announce, /resolved === task\.last_launched_with\) continue/,
      "the announcer must be a plain inequality, so a reset re-announces too");
    assert.ok(!/setTaskLauncher/.test(announce),
      "announcing must not re-pin — the alias IS what resolves back");
    // 2) `/model` adoption must skip an alias. It writes the concrete launcher
    //    it matched, which on a failed-over session would replace the alias with
    //    the gateway member and strand the task there for good.
    const adopt = swap.slice(
      swap.indexOf("export function maybeAdoptModelLauncher("),
      swap.indexOf("export async function compactAndRestart(")
    );
    assert.match(adopt, /waterfallMember\(launcherPin\(task\.launcher_name, settings\), settings\)\) return/,
      "model adoption must leave a waterfall pin alone — including an unpinned task's default");
    // 3) Resolution stays per-read: the task resource computes launcher_resolved
    //    rather than reading a stored column, which is the whole reason a reset
    //    needs no write at all.
    const present = fs.readFileSync(path.join(ROOT, "app/api/v2/tasks/present.ts"), "utf8");
    // (Through a helper that reads a throw — no harness on — as null.)
    assert.match(present, /launcher_resolved: resolvedLauncherName\(/,
      "launcher_resolved must be derived on every read, never stored");
    assert.match(present, /return resolveInteractiveLauncher\(pin\)\.name/,
      "launcher_resolved must be derived on every read, never stored");
  });

  it("fails over ONLY on a session bucket read at 100%, never on an unread seat", () => {
    // The bug this pins: computeStatusUsage() DROPS a seat whose read failed
    // (429 on the usage endpoint, expired token, the server tree having lost
    // keychain access — seats[] came back empty), and counting absent as
    // exhausted walked a session sitting at 0% onto the paid gateway, where it
    // stayed for as long as the read stayed broken. Ignorance is not exhaustion.
    const fn = SETTINGS_SRC.slice(
      SETTINGS_SRC.indexOf("function seatHasSessionBudget("),
      SETTINGS_SRC.indexOf("function launcherSeatId(")
    );
    assert.match(fn, /if \(!seat\?\.available\) return true/, "unread seat ⇒ assume budget");
    assert.ok(!/return false/.test(fn), "only a utilization reading may fail over");
    assert.match(fn, /utilization >= SESSION_EXHAUSTED_AT/, "a full bucket ⇒ exhausted");
  });

  it("fails over on a full WEEKLY window, not just the 5-hour session", () => {
    // The bug this pins: the seat read session 36% / weekly 100% — the 5-hour
    // window had room and the all-models weekly was spent, so nothing could
    // run, yet `waterfallMember` kept resolving to the subscription member and
    // `announceWaterfallMoves` emitted nothing. No task.changed ⇒ no refetch ⇒
    // the client never raised the Compact/Stop-and-Swap overlay, for the two
    // days a weekly reset takes. Either window exhausts the seat.
    const fn = SETTINGS_SRC.slice(
      SETTINGS_SRC.indexOf("function seatHasSessionBudget("),
      SETTINGS_SRC.indexOf("function launcherSeatId(")
    );
    assert.match(fn, /b\.id === "session" \|\| b\.id === "weekly"/,
      "both the 5-hour and the all-models weekly bucket must exhaust the seat");
    // Scoped weeklies are per-MODEL; this function only knows the seat, so a
    // `weekly_opus` at 100 must NOT strand a Fable card on the gateway. Match
    // on CODE only — the prose above names those ids too.
    const code = fn.replace(/\/\/.*$/gm, "");
    assert.ok(!/weekly_opus|weekly_fable|startsWith\("weekly/.test(code),
      "scoped per-model weeklies must not be counted here");
  });

  it("treats the session as exhausted BELOW a 100% reading", () => {
    // The bug this pins: `utilization < 100` meant the waterfall never fired on
    // the one condition it exists for. The seat read 98% while every live
    // session was already parked on "Usage limit reached · continuing
    // automatically at 4:40pm" — the cap engages before the number says it has,
    // and the reading is up to ~20 min stale on top (TOKEN_CACHE_MS against the
    // 10-min cron). An exact-100 test is unreachable in practice.
    const m = SETTINGS_SRC.match(/const SESSION_EXHAUSTED_AT = (\d+);/);
    assert.ok(m, "SESSION_EXHAUSTED_AT must exist and be a literal");
    const at = Number(m[1]);
    assert.ok(at < 100, `the threshold must leave margin for lag, got ${at}`);
    assert.ok(at >= 80, `the threshold must not fail over on a half-used window, got ${at}`);
  });

  it("fails over an UNPINNED task — the default launcher is itself the alias", () => {
    // The bug this pins: both waterfall guards asked
    // `waterfallMember(task.launcher_name)`, and an unpinned task has
    // launcher_name === null. Null is not "no waterfall" — such a task runs
    // `default_launcher`, which on a preset install IS `waterfall-opus`. So the
    // announcer skipped every card the user never pinned by hand (the common
    // case) and no live session ever fired the swap overlay on exhaustion.
    const swap = fs.readFileSync(path.join(ROOT, "lib/launcher_swap.ts"), "utf8");
    assert.match(swap, /function launcherPin\(/, "the null-pin resolution must be shared");
    assert.match(swap, /return pin \?\? settings\.default_launcher/,
      "an unpinned task runs the configured default");
    // Neither guard may ask the raw column again.
    assert.ok(!/waterfallMember\(task\.launcher_name/.test(swap),
      "every waterfall guard must resolve the null pin first");
    assert.equal(
      (swap.match(/waterfallMember\(launcherPin\(/g) ?? []).length, 2,
      "both guards (the announcer and /model adoption) go through launcherPin"
    );
  });
});
