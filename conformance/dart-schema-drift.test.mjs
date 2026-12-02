/**
 * Guards D3's drift check: `scripts/check-dart-schemas.sh` really fails when
 * `lib/api_v2/schemas/` and `flutter_client/lib/api/models/` disagree.
 *
 * The failure this catches is the check rotting into a no-op. A drift check
 * that always exits 0 — because the generator silently skipped a construct it
 * could not read, or because a diff was compared the wrong way round — is worse
 * than no check: the Flutter gate goes green while the models drift, and the
 * first symptom is a decode error on a screen. So both directions are asserted
 * here, in a committed test, rather than trusted.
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
const SCHEMA_DIR = path.join(REPO_ROOT, "lib", "api_v2", "schemas");
const MODEL_DIR = path.join(REPO_ROOT, "flutter_client", "lib", "api", "models");

/** Everything the generator and the check script touch, and nothing else. */
const COPIED = [
  "lib/api_v2",
  "lib/columns.ts",
  "flutter_client/tool/gen_models.mjs",
  "flutter_client/lib/api/models",
  "scripts/check-dart-schemas.sh",
];

const temps = [];

function sandbox() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-drift-"));
  temps.push(dir);
  for (const rel of COPIED) {
    const target = path.join(dir, rel);
    fs.mkdirSync(path.dirname(target), { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, rel), target, { recursive: true });
  }
  return dir;
}

const check = (dir) =>
  spawnSync("bash", [path.join(dir, "scripts", "check-dart-schemas.sh")], { encoding: "utf8" });

after(() => {
  for (const dir of temps) fs.rmSync(dir, { recursive: true, force: true });
});

describe("the Dart/zod drift check", () => {
  it("passes on the committed tree", () => {
    const run = check(sandbox());
    assert.equal(run.status, 0, `expected a clean tree to pass:\n${run.stdout}${run.stderr}`);
  });

  it("fails when a field is appended to a schema", () => {
    const dir = sandbox();
    const version = path.join(dir, "lib", "api_v2", "schemas", "version.ts");
    fs.appendFileSync(version, "\nexport const drifted = z.object({ drifted: z.boolean() });\n");

    const run = check(dir);
    assert.notEqual(run.status, 0, "an added schema field must fail the check");
    assert.match(`${run.stdout}${run.stderr}`, /no longer match/);
  });

  it("fails when a generated model is edited by hand", () => {
    const dir = sandbox();
    const model = path.join(dir, "flutter_client", "lib", "api", "models", "version.dart");
    fs.writeFileSync(model, fs.readFileSync(model, "utf8").replace("final int behind;", "final num behind;"));

    const run = check(dir);
    assert.notEqual(run.status, 0, "a hand-edited model must fail the check");
  });

  it("fails loudly on a zod construct the generator cannot read", () => {
    // The whole check rests on this: an unsupported construct must ERROR, never
    // be skipped. A generator that quietly drops what it does not understand
    // would keep passing while the models lost a resource.
    const dir = sandbox();
    const version = path.join(dir, "lib", "api_v2", "schemas", "version.ts");
    fs.appendFileSync(version, "\nexport const exotic = z.somethingNobodyTaught();\n");

    const run = check(dir);
    assert.notEqual(run.status, 0, "an unknown zod factory must fail the check");
    assert.match(`${run.stdout}${run.stderr}`, /unsupported zod factory/);
  });

  it("generates one model file per schema group", () => {
    const groups = fs
      .readdirSync(SCHEMA_DIR)
      .filter((f) => f.endsWith(".ts"))
      .map((f) => f.replace(/\.ts$/, ""))
      .sort();
    const models = fs
      .readdirSync(MODEL_DIR)
      .filter((f) => f.endsWith(".dart"))
      .map((f) => f.replace(/\.dart$/, ""))
      .sort();

    assert.ok(groups.length > 0, "there should be schema groups to generate from");
    assert.deepEqual(models, groups, "every schema group needs its own generated Dart file");
  });
});
