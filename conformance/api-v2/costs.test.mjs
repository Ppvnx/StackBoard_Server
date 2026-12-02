/**
 * The costs group: what the Costs page reads.
 *
 * The one thing worth pinning here is that `by_day` is the WHOLE window and not
 * just the days that billed — a quiet weekend used to drop out of the series,
 * so a seven-day window arrived as four bars and the chart stopped being a
 * week. The transcript is written into the harness's own
 * `STACKBOARD_CLAUDE_PROJECTS` tree, so this never reads the real board's
 * history, and the duplicate `requestId` line is the dedupe guard from
 * lib/claude_cost riding along: one response, three content blocks, one bill.
 */
import assert from "node:assert/strict";
import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { DB_PATH, api, startHost, stopHost } from "../helpers/host.mjs";

const DAY = 86_400_000;
const dayKey = (d) =>
  `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;

let host;

before(async () => {
  host = await startHost();
  const dir = path.join(path.dirname(DB_PATH), "claude-projects", "-tmp-costs");
  await mkdir(dir, { recursive: true });
  const at = new Date(Date.now() - 3 * DAY);
  const line = (requestId) =>
    JSON.stringify({
      type: "assistant",
      cwd: "/tmp/costs",
      requestId,
      timestamp: at.toISOString(),
      message: {
        model: "claude-sonnet-5",
        usage: { input_tokens: 1000, output_tokens: 500, cache_read_input_tokens: 0 },
      },
    });
  // Two lines, ONE requestId: the same response written again as its next
  // content block, which must not bill twice.
  await writeFile(path.join(dir, "11111111-2222-3333-4444-555555555555.jsonl"), `${line("req_a")}\n${line("req_a")}\n`);
});

after(() => stopHost(host));

describe("GET /api/v2/costs", () => {
  it("serves every day in the window, billed or not", async () => {
    const { by_day } = await api("/api/v2/costs?window=7d&refresh=1");
    assert.equal(by_day.length, 7, "a 7-day window is 7 columns");
    const days = by_day.map((d) => dayKey(new Date(d.day)));
    const expected = Array.from({ length: 7 }, (_, i) => dayKey(new Date(Date.now() - (6 - i) * DAY)));
    assert.deepEqual(days, expected, "consecutive local days ending today");
    const spent = by_day.filter((d) => d.cost_usd > 0);
    assert.equal(spent.length, 1, "only the day the transcript ran billed");
    assert.equal(spent[0].day, new Date(`${dayKey(new Date(Date.now() - 3 * DAY))}T00:00:00`).getTime());
    assert.equal(spent[0].input_tokens, 1000, "the repeated content block is not a second bill");
    assert.equal(spent[0].output_tokens, 500);
  });
});
