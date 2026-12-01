/**
 * The OAuth usage endpoint's rate limit, and why the seats were pinned at 429.
 *
 * `https://api.anthropic.com/api/oauth/usage` limits per *ACCOUNT*, and every
 * live `claude` session polls it for its own /usage display — so a board running
 * a fleet of them has almost no budget left for its own pulls. Three things
 * conspired to spend it anyway, and each is pinned here:
 *
 *   1. TOKEN_CACHE_MS was 60s against an every-2-min cron, so every single cron
 *      tick was a live call (~30/hour).
 *   2. There are two seats, so every number above doubled. They are two
 *      SEPARATE accounts (the keychain login, and the
 *      `claude-sub` provider's setup-token), each with its own quota — so the
 *      backoff is correctly per-token, not shared.
 *   3. A 429 answers `retry-after: ~3500` (an hour). The backoff capped it at
 *      10 min, so we re-hit the endpoint ~6x per penalty window and kept it
 *      renewed. The throttling was self-sustaining, not upstream flakiness.
 *
 * The route can't be imported outside Next, so these are source pins — same
 * convention as test/codex-usage.test.mjs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("OAuth usage rate-limit backoff (pinned — not importable outside Next)", () => {
  const route = read("lib/usage_snapshot.ts");

  it("honours the full retry-after the server asks for", () => {
    // The cap exists only against a nonsense header; it must stay well above
    // the ~1h the endpoint actually asks for, or we re-enter the penalty box.
    const m = /const ttl = Math\.min\(Math\.max\(30_000, retryAfterMs\), ([^)]+)\);/.exec(route);
    assert.ok(m, "retry-after backoff not found");
    const capMs = Function(`"use strict";return (${m[1]})`)();
    assert.ok(capMs >= 3600_000, `backoff cap ${capMs}ms must cover a 1h retry-after`);
  });

  it("stops calling a throttled token until retry-after is up", () => {
    // The failed entry IS the backoff: it is cached with expiresAt = now + ttl,
    // and the cache check at the top of the fetch returns before any request.
    assert.match(route, /usageCache\.set\(token, \{ result, expiresAt: Date\.now\(\) \+ ttl \}\);/);
    assert.match(route, /if \(cached && cached\.expiresAt > now\) return cached\.result;/);
  });

  it("keeps the steady-state cadence off the cron's heels", () => {
    // A cron tick must normally HIT the cache; only every Nth pull goes live.
    const m = /const TOKEN_CACHE_MS = ([^;]+);/.exec(route);
    assert.ok(m, "TOKEN_CACHE_MS not found");
    const ttlMs = Function(`"use strict";return (${m[1]})`)();
    const cron = /key: "builtin:usage-refresh"[\s\S]*?initialSchedule: \(\) => "\*\/(\d+) \* \* \* \*"/.exec(
      read("lib/cron.ts")
    );
    assert.ok(cron, "usage-refresh cron schedule not found");
    const cronMs = Number(cron[1]) * 60_000;
    assert.ok(
      ttlMs >= 5 * 60_000,
      `TOKEN_CACHE_MS ${ttlMs}ms is too short for an account-scoped limit`
    );
    assert.ok(
      cronMs >= ttlMs,
      `cron every ${cronMs}ms misses a ${ttlMs}ms cache every tick — that is a live call each time`
    );
  });

  it("still serves stale-but-good buckets rather than blanking the seat", () => {
    assert.match(route, /function lastGoodFor\(token: string\): FetchResult \| null/);
    assert.match(route, /LAST_GOOD_MAX_AGE_MS = 3 \* 60 \* 60_000/);
  });
});
