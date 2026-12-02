/**
 * The judge's "empty completions response" (72 of 119 calls, Oct 2–6 2026).
 *
 * The judge ran MiniMax M3 through Bifrost's OpenAI path. The model reasons
 * before it answers, that reasoning counts against max_tokens, and the one-shot
 * default is 256 — so on real transcripts the budget was routinely spent before
 * the first byte of JSON (finish_reason=length, empty content) or ran out
 * mid-JSON ("unparseable output JSON"). The reasoning switch was gated on the
 * BASE URL matching the provider, which a gateway URL never does; the empty
 * answer was retried once (same request, same result) and logged as a
 * placeholder. lib/llm.ts carried a second copy of the same fetch for the Slack
 * title/link and per-task summary agents, which run on the same launcher.
 *
 * Measured on the judge's own prompt (10 calls each): `reasoning_effort:"none"`
 * ⇒ 10/10 valid, ~0.9s; without it at 256 ⇒ 2 of 3 empty; `"low"` ⇒ 256/256
 * reasoning tokens every time; `reasoning_effort` + `response_format`
 * json_schema ⇒ 6/10 ran past the closing brace until max_tokens. On 26 real
 * stop transcripts against an Opus+Sonnet consensus, reasoning ON agreed 89–94%
 * (off: 78–89%), so Fireworks keeps reasoning with 1024 tokens of headroom and
 * falls back to reasoning-off only when that is still exhausted. These modules
 * import node-pty and the DB, so the rules are pinned as source.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("a reasoning model cannot starve the judge's answer", () => {
  const backends = read("lib/llm_backends.ts");

  it("keeps Fireworks reasoning ON with headroom, gated on the MODEL too", () => {
    // Bifrost fronts Fireworks under its own base URL and names the upstream in
    // the model id (`fireworks/accounts/…`) — a base-URL-only gate is how the
    // judge ran with reasoning on and no headroom.
    assert.match(backends, /const isFireworks = \/fireworks\/i\.test\(base\) \|\| \/\^fireworks\\\/\/i\.test\(model\);/);
    assert.match(backends, /const FIREWORKS_REASONING_HEADROOM = 1024;/);
    assert.match(backends, /classifier && isFireworks && !reasoningOff\s*\?\s*maxTokens \+ FIREWORKS_REASONING_HEADROOM/);
    // the switch is sent on the FALLBACK attempt only — reasoning is what the
    // eval showed is worth keeping (89–94% vs 78–89% consensus agreement)
    assert.match(backends, /\.\.\.\(classifier && isFireworks && reasoningOff \? \{ reasoning_effort: "none" \} : \{\}\)/);
  });

  it("never pairs the switch with structured output", () => {
    // The pair is pathological on Fireworks (see header) — and a schema cannot
    // fix a budget that is spent before content starts.
    assert.doesNotMatch(backends, /response_format\s*:/);
  });

  it("falls back to reasoning-off once on Fireworks, reports the budget elsewhere", () => {
    const fn = backends.slice(backends.indexOf("export async function callViaOpenAi"), backends.indexOf("export async function callViaCli"));
    assert.match(fn, /finish_reason === "length"/);
    assert.match(fn, /no answer within max_tokens=\$\{maxTokens\} \(finish_reason=length/);
    const idx = fn.indexOf('finish_reason === "length"');
    const branch = fn.slice(idx, idx + 600);
    // Fireworks: flip the switch and go round once more …
    assert.match(branch, /if \(classifier && isFireworks && !reasoningOff\) \{\s*reasoningOff = true;\s*continue;/);
    // … anyone else: the same request thinks the same way again, so return now
    assert.match(branch, /return \{ error: lastErr \};/);
    // and the loop is still two attempts, so the fallback is the last word
    assert.match(fn, /for \(let attempt = 0; attempt < 2; attempt\+\+\)/);
  });

  it("gives lib/llm.ts no fetch of its own — one API call path for every one-shot", () => {
    const llm = read("lib/llm.ts");
    assert.doesNotMatch(llm, /\$\{base\.replace\([^)]*\)\}\/(chat\/completions|v1\/messages)|"anthropic-version"/);
    // The backends are imported, not re-implemented. The type list after them is
    // open on purpose — `LlmUsage` joined it when one-shot spend started being
    // recorded (lib/costs) — because what this pins is the CALL path, and a type
    // carries no fetch.
    assert.match(
      llm,
      /import \{\s*callViaApi,\s*callViaOpenAi,[^}]*type LlmRaw[^}]*\} from "\.\/llm_backends";/
    );
    // the openai path is a classifier call there too: every runOneShot caller on
    // that path is a short structured output
    assert.match(llm, /callViaOpenAi\([^)]*,\s*true\s*\)/s);
  });
});
