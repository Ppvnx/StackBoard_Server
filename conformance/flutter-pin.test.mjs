/**
 * Guards D2's pin: the Flutter SDK version is committed, and the README that tells a
 * second machine how to install it agrees with that pin.
 *
 * The failure this catches is silent and expensive — someone bumps `.flutter-version`
 * without touching the README, so the documented download URL and SHA-256 still fetch
 * the OLD SDK. `flutter build macos` keeps passing on the machine that already has the
 * new one, and the "a second machine builds the same thing" claim is quietly false.
 *
 * No host and no network: these are file reads plus `git check-ignore`.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const CLIENT = path.join(REPO_ROOT, "flutter_client");

const read = (rel) => fs.readFileSync(path.join(CLIENT, rel), "utf8");

describe("flutter_client SDK pin", () => {
  const pin = read(".flutter-version").trim();

  it("pins a bare semver in .flutter-version", () => {
    // Bare on purpose — `fvm` and `asdf-flutter` read this file, so extra prose breaks them.
    assert.match(pin, /^\d+\.\d+\.\d+$/, `.flutter-version should be a bare version, got ${JSON.stringify(pin)}`);
  });

  it("documents a download checksum for the pinned version on both Mac architectures", () => {
    const readme = read("README.md");
    // Rows look like: | 3.44.9 | `arm64` | `9b58…` |
    const rows = [...readme.matchAll(/^\|\s*(\S+)\s*\|\s*`(arm64|x64)`\s*\|\s*`([0-9a-f]{64})`\s*\|/gm)];
    const forPin = rows.filter((r) => r[1] === pin);
    const arches = forPin.map((r) => r[2]).sort();

    assert.deepEqual(
      arches,
      ["arm64", "x64"],
      `README.md needs a SHA-256 row for ${pin} on both arm64 and x64; found rows for ` +
        `${JSON.stringify(rows.map((r) => `${r[1]}/${r[2]}`))}`
    );
  });

  it("shows the pinned version in the README's expected `flutter --version` output", () => {
    const readme = read("README.md");
    assert.ok(
      readme.includes(`# Flutter ${pin} •`),
      `README.md's step 4 sample output should read "Flutter ${pin} •" so the pin check is unambiguous`
    );
  });

  it("keeps the Dart SDK constraint in pubspec.yaml satisfiable", () => {
    // The pin is the Flutter version; pubspec records the Dart SDK that ships inside it.
    // A missing constraint means `flutter pub get` accepts any SDK at all.
    assert.match(read("pubspec.yaml"), /^environment:\n\s+sdk:\s*\^\d+\.\d+\.\d+$/m);
  });
});

describe("flutter_client build artefacts are ignored", () => {
  // Asserts the real ignore stack (root .gitignore + the two generated nested ones),
  // not that some string appears in some file.
  const ignored = (rel) => {
    try {
      execFileSync("git", ["check-ignore", "-q", "--", rel], { cwd: REPO_ROOT });
      return true;
    } catch {
      return false;
    }
  };

  for (const rel of [
    "flutter_client/build/macos/Build/Products/Debug/StackBoard.app",
    "flutter_client/.dart_tool/package_config.json",
    "flutter_client/macos/Flutter/ephemeral/Flutter-Generated.xcconfig",
    "flutter_client/macos/Pods/Manifest.lock",
    "flutter_client/flutter_client.iml",
  ]) {
    it(`ignores ${rel}`, () => {
      assert.ok(ignored(rel), `${rel} is a build artefact and must not show up in \`git status\``);
    });
  }

  it("still tracks the sources a clean checkout needs", () => {
    for (const rel of [
      "flutter_client/.flutter-version",
      "flutter_client/README.md",
      "flutter_client/pubspec.yaml",
      "flutter_client/lib/main.dart",
      "flutter_client/macos/Runner/Info.plist",
    ]) {
      assert.equal(ignored(rel), false, `${rel} must be committed, not ignored`);
    }
  });
});

describe("flutter_client build artefacts are outside the TypeScript project", () => {
  // `flutter pub get` checks firebase_messaging's whole pub package into
  // build/{macos,ios}/SourcePackages/, and its example/ ships a TypeScript service
  // worker that imports `firebase/app`. tsconfig's `include` is `**/*.ts`, so running
  // the Flutter gate used to turn `npm run typecheck` red on code nobody here wrote —
  // invisible on a fresh clone (build/ is gitignored) and invisible to `npm run gate`
  // (its mirror rsyncs without build/). Resolve the real include/exclude against a
  // probe file rather than grepping tsconfig for a string.
  it("excludes a .ts file under flutter_client/build from the resolved file list", async () => {
    const ts = (await import("typescript")).default;
    const dir = path.join(CLIENT, "build", "__tsconfig_exclusion_probe__");
    const probe = path.join(dir, "probe.ts");
    fs.mkdirSync(dir, { recursive: true });
    fs.writeFileSync(probe, "import { nope } from 'not-a-real-package';\nexport const x: number = nope;\n");
    try {
      const configPath = path.join(REPO_ROOT, "tsconfig.json");
      const { config, error } = ts.readConfigFile(configPath, ts.sys.readFile);
      assert.equal(error, undefined, "tsconfig.json must parse");
      const parsed = ts.parseJsonConfigFileContent(config, ts.sys, REPO_ROOT);
      const hit = parsed.fileNames.find((f) => path.resolve(f) === probe);
      assert.equal(hit, undefined, `${probe} is typechecked; tsconfig must exclude flutter_client/build`);
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });
});
