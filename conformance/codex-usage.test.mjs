/**
 * Codex usage: the fields a personal ChatGPT plan reports, pinned as source.
 *
 * `/wham/usage` meters a plus/pro login exactly the way Claude does — a 5-hour
 * session window and a weekly one, nested under `rate_limit` as
 * `primary_window` / `secondary_window` with `limit_window_seconds` and an
 * epoch `reset_at`. StackBoard used to look for `primary` / `window_duration_mins`
 * / `resets_at` at the top level, found none of them, and rendered a Codex panel
 * with no bars at all. The normalizer lives in lib/usage_snapshot (which can't be
 * imported outside Next), so its unwrap points are pinned as source here.
 *
 * The presentation half used to live in `components/usageFormat.ts` and was
 * covered here too; it went with the React UI (the native client reimplements it
 * in `flutter_client/lib/shell/nav_usage.dart`), so only the host-side pins
 * remain.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("usage route parsing (pinned — not importable outside Next)", () => {
  const route = read("lib/usage_snapshot.ts");

  it("reads the window fields /wham/usage actually sends", () => {
    assert.match(route, /"limitWindowSeconds", "limit_window_seconds"/);
    assert.match(route, /epochToIso\(pick\(obj, "resetAt", "reset_at"\)\)/);
  });

  it("unwraps the nested rate_limit that holds both windows", () => {
    assert.match(route, /pick\(obj, "rateLimit", "rate_limit"\)\) \?\? obj/);
    // the root candidate hands the wrapper over as `rate_limit`, not as a window
    assert.match(route, /limitName: "Codex",\s*\n\s*rate_limit: json\.rate_limit,/);
  });

  it("carries the plan type up to the UI", () => {
    assert.match(route, /planType: asString\(json\.plan_type\)/);
  });
});

describe("a cancelled Claude subscription drops its seat", () => {
  const route = read("lib/usage_snapshot.ts");

  it("only fires when the profile positively says the seat is dead", () => {
    // All four clauses must hold: a terminal status AND no Pro, Max or team
    // entitlement. Any missing clause could hide a seat that still bills.
    assert.match(
      route,
      /DEAD_SUBSCRIPTION\.test\(json\.organization\?\.subscription_status \?\? ""\) &&\s*\n\s*!json\.account\?\.has_claude_max &&\s*\n\s*!json\.account\?\.has_claude_pro &&\s*\n\s*!json\.organization\?\.seat_tier/
    );
    assert.match(route, /let subscribed = true;/); // a failed profile fetch keeps the seat
  });

  it("drops the seat on both the local and the remote path", () => {
    assert.match(route, /if \(!subscribed\) continue;/);
    assert.match(route, /if \(!subscribed\) return null;/);
  });
});
