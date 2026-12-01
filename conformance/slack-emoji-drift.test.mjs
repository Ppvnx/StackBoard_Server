/**
 * Guards D11's emoji drift check: `scripts/check-slack-emoji.sh` really fails
 * when `lib/slackEmoji.ts` and `flutter_client/lib/ui/slack_emoji.dart`
 * disagree.
 *
 * The failure this catches is the check rotting into a no-op. The standard
 * `:shortcode:` table is on no wire — it is the same everywhere, so both clients
 * ship a copy (docs/api_v2/slack.md) — and a check that always exits 0, because
 * the generator's line pattern stopped matching or a diff was compared the wrong
 * way round, lets the two copies drift while the Flutter gate stays green. The
 * first symptom would be a feed showing `:tada:` where the web shows 🎉.
 *
 * So both directions are asserted, plus the generator's own refusal to emit an
 * empty table off a source it no longer recognises — which is what would make
 * the whole check vacuously true.
 *
 * Nothing here mutates the working tree. Each case runs against a COPY holding
 * only what the generator reads, which doubles as proof that the check needs no
 * `node_modules` and never opens the board's SQLite.
 */
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/** Everything the generator and the check script touch, and nothing else. */
const COPIED = [
  "lib/slackEmoji.ts",
  "flutter_client/tool/gen_slack_emoji.mjs",
  "flutter_client/lib/ui/slack_emoji.dart",
  "scripts/check-slack-emoji.sh",
];

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-emoji-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-slack-emoji.sh")], { encoding: "utf8" });

const generate = (dir) =>
  spawnSync("node", [path.join(dir, "flutter_client", "tool", "gen_slack_emoji.mjs")], {
    encoding: "utf8",
  });

const source = (dir) => path.join(dir, "lib", "slackEmoji.ts");
const dart = (dir) => path.join(dir, "flutter_client", "lib", "ui", "slack_emoji.dart");

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the Slack emoji drift check", () => {
  it("passes on the committed tree", () => {
    const result = check(sandbox());
    assert.equal(result.status, 0, result.stdout + result.stderr);
    assert.match(result.stdout, /matches lib\/slackEmoji\.ts/);
  });

  it("fails when the Dart table is edited by hand", () => {
    const dir = sandbox();
    const file = dart(dir);
    fs.writeFileSync(
      file,
      fs.readFileSync(file, "utf8").replace("'zzz': '💤',", "'zzz': '🛌',")
    );
    const result = check(dir);
    assert.notEqual(result.status, 0, "an edited Dart table must fail the check");
    assert.match(result.stderr, /Regenerate and commit/);
  });

  it("fails when the host's table gains an emoji the Dart does not have", () => {
    const dir = sandbox();
    const file = source(dir);
    fs.writeFileSync(
      file,
      fs.readFileSync(file, "utf8").replace('  "zzz": "💤",', '  "zzz": "💤",\n  "zzzz": "😴",')
    );
    const result = check(dir);
    assert.notEqual(result.status, 0, "a new host emoji must fail the check");

    // …and regenerating is what fixes it, which is what the failure says to do.
    assert.equal(generate(dir).status, 0);
    assert.equal(check(dir).status, 0);
    assert.match(fs.readFileSync(dart(dir), "utf8"), /'zzzz': '😴',/);
  });

  it("refuses a reshaped source rather than emitting an empty table", () => {
    const dir = sandbox();
    // The table is generated upstream too, so it CAN be reshaped. If that ever
    // happens the generator has to stop, not quietly write a map with nothing in
    // it — which would pass the diff on the next commit and silently drop every
    // emoji from the client.
    fs.writeFileSync(source(dir), "export const SLACK_EMOJI = {};\n");
    const result = generate(dir);
    assert.notEqual(result.status, 0, "an unrecognisable source must throw");
    assert.match(result.stderr, /has the generated table changed shape/);
  });
});
