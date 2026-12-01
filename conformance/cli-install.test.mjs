/**
 * M3-F4 (D2) — the `stackboard` launcher, its installer, and what documents them.
 *
 * The bundle carries `cli/stackboard.mjs` and the Node that runs it; this card
 * makes it reachable as a `stackboard` command on a machine with no toolchain.
 * That is not a developer convenience — the Manager pool spawns sessions that
 * triage the notification hub THROUGH this CLI, so a packaged machine without it
 * loses an autonomous path with no error a human ever sees.
 *
 * Three things can rot here, and each has a direction:
 *
 *   the launcher   — must name the bundled Node outright. The moment it says
 *                    `env node` or `#!/usr/bin/env node` it works on the
 *                    developer's machine and on no one else's, and the failure
 *                    is a `command not found` nobody sees.
 *   the installer  — renders the template. A placeholder added to one and not
 *                    the other ships a launcher with a literal `@NODE@` in it,
 *                    so the two are compared BOTH ways; and the render is
 *                    exercised from a bundle path carrying every character that
 *                    means something to sed or to a shell, because a macOS
 *                    volume name is user-typed and `Work & Home` is ordinary.
 *   the docs       — README's one-line `sudo install …` is the alternative for
 *                    someone who will not run a script. It has to install the
 *                    same file, in the same mode, to the same directory.
 *
 * The render is exercised for real against a fake bundle in a temp directory —
 * no network, no build, no board, and nothing installed on this machine.
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, before, describe, it } from "node:test";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const TEMPLATE = path.join(REPO, "packaging", "macos", "stackboard-launcher");
const INSTALLER = path.join(REPO, "scripts", "install-cli.sh");
const README = path.join(REPO, "README.md");

const read = (p) => fs.readFileSync(p, "utf8");

/**
 * The lines that actually run — comments and blanks are prose, not behaviour.
 * The shebang is kept: `#!` is the one `#` line the kernel reads.
 */
const code = (text) =>
  text
    .split("\n")
    .filter((line, i) => line.trim() && (!line.trim().startsWith("#") || (i === 0 && line.startsWith("#!"))))
    .join("\n");

describe("the launcher template", () => {
  const template = read(TEMPLATE);

  it("execs the bundled Node against the bundled CLI, and nothing else", () => {
    assert.equal(
      code(template),
      `#!/bin/sh\nexec '@NODE@' '@CLI@' "$@"`,
      "the launcher is one exec — anything more is logic that has to be kept in sync with the CLI",
    );
  });

  it("never resolves an interpreter from PATH", () => {
    // The whole point: D3 launches with `PATH` scrubbed to the default login
    // path, where there is no `node` at all — and the machine's own Node may be
    // an odd major, on which better-sqlite3 and node-pty both break.
    assert.doesNotMatch(template, /^\s*(exec\s+)?(\/usr\/bin\/)?env\s/m);
    assert.doesNotMatch(code(template), /(^|[^@/"])\bnode\b/);
  });

  it("passes argv through rather than naming arguments", () => {
    assert.match(code(template), /"\$@"/);
  });
});

describe("the installer renders every placeholder", () => {
  const template = read(TEMPLATE);
  const installer = read(INSTALLER);

  const placeholders = new Set(template.match(/@[A-Z_]+@/g) ?? []);
  const substitutions = new Set(
    [...installer.matchAll(/s\|(@[A-Z_]+@)\|/g)].map((m) => m[1]),
  );

  it("substitutes exactly the placeholders the template declares", () => {
    assert.deepEqual(
      [...placeholders].sort(),
      [...substitutions].sort(),
      "a placeholder in one file and not the other ships a launcher with a literal @TOKEN@ in it",
    );
    assert.ok(placeholders.size > 0, "the template has no placeholders — did it stop being a template?");
  });
});

/**
 * A bundle in every respect the installer reads: a manifest naming the two
 * paths, an executable standing in for the pinned Node, and the template beside
 * them. `node` is a parameter because the post-install probe runs it, and a
 * bundle whose runtime does NOT work is half of what is asserted below.
 */
const makeBundle = (root, node = 'echo "argv: $*"') => {
  fs.mkdirSync(path.join(root, "bin"), { recursive: true });
  fs.mkdirSync(path.join(root, "cli"), { recursive: true });
  fs.mkdirSync(path.join(root, "packaging", "macos"), { recursive: true });
  fs.writeFileSync(
    path.join(root, "bundle.json"),
    JSON.stringify({ name: "stackboard-host", nodeBin: "bin/node", entry: "cli/stackboard.mjs" }, null, 2),
  );
  fs.writeFileSync(path.join(root, "bin", "node"), `#!/bin/sh\n${node}\n`, { mode: 0o755 });
  fs.writeFileSync(path.join(root, "cli", "stackboard.mjs"), "// stand-in\n");
  fs.copyFileSync(TEMPLATE, path.join(root, "packaging", "macos", "stackboard-launcher"));
  return root;
};

/** The installer's own `quote()`, mirrored: `'…'` makes any path one shell word. */
const shq = (s) => `'${s.replaceAll("'", String.raw`'\''`)}'`;

/**
 * Every character that means something to one of the three layers a bundle path
 * crosses — sed's replacement text (`&` is the whole match, `\` escapes), sed's
 * delimiter (`|`), and the launcher's own shell (`'`, `"`, `$`, a backtick) —
 * in one volume name nobody would look at twice. `cli_install.dart` already
 * asserts these occur here: its AppleScript escaping exists because "the command
 * is built from absolute paths, which on macOS may contain either".
 */
const HOSTILE = String.raw`Work & Home \ q"uote 'apos' A|B $V ` + "`tick`";

describe("the installer, run for real", () => {
  const TMP = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-cli-"));
  after(() => fs.rmSync(TMP, { recursive: true, force: true }));

  const bundle = path.join(TMP, HOSTILE, "host");
  const dest = path.join(TMP, "bin");
  const launcher = path.join(dest, "stackboard");
  let stdout;

  // `before`, not the describe body: an exception thrown while collecting the
  // suite marks it ✖ and still exits 0, so a render this whole block exists to
  // catch would sail through `npm test`.
  before(() => {
    makeBundle(bundle);
    fs.mkdirSync(dest);
    stdout = execFileSync("sh", [INSTALLER, bundle, dest], { encoding: "utf8" });
  });

  it("installs an executable launcher", () => {
    assert.match(stdout, /^installed /m);
    assert.equal(fs.statSync(launcher).mode & 0o777, 0o755);
  });

  it("leaves no placeholder behind", () => {
    assert.doesNotMatch(read(launcher), /@[A-Z_]+@/);
  });

  it("bakes in the ABSOLUTE paths the manifest named, quoted", () => {
    // Absolute, because the launcher lands in `/usr/local/bin` with nothing
    // around it — unlike `packaging/windows/stackboard.cmd`, which the MSI
    // installs beside the bundle and which finds it from `%~dp0`. Quoted,
    // because the render is the one place three escaping layers meet: an
    // unescaped `&` used to install a launcher naming a path that does not exist.
    assert.equal(
      code(read(launcher)),
      `#!/bin/sh\nexec ${shq(`${bundle}/bin/node`)} ${shq(`${bundle}/cli/stackboard.mjs`)} "$@"`,
    );
  });

  it("runs, with argv passed straight through", () => {
    const out = execFileSync(launcher, ["task", "list", "--json"], { encoding: "utf8" });
    assert.equal(out.trim(), `argv: ${path.join(bundle, "cli/stackboard.mjs")} task list --json`);
  });

  it("refuses a directory that is not a bundle", () => {
    assert.throws(
      () => execFileSync("sh", [INSTALLER, TMP, dest], { stdio: "pipe" }),
      /not a host bundle/,
    );
  });
});

describe("a launcher that fails its own probe is not left behind", () => {
  // `cliInstalledProbeProvider` reads the file's mere EXISTENCE as an answer —
  // "the DISK beats an unanswered preference" — so a broken launcher left at the
  // destination suppresses the app's offer on every machine whose preference is
  // absent, and `stackboard` stays broken for the Manager pool.
  const TMP = fs.mkdtempSync(path.join(os.tmpdir(), "stackboard-cli-bad-"));
  after(() => fs.rmSync(TMP, { recursive: true, force: true }));

  const bundle = makeBundle(path.join(TMP, "host"), "exit 1");
  const dest = path.join(TMP, "bin");
  fs.mkdirSync(dest);

  it("fails, and removes it again", () => {
    assert.throws(
      () => execFileSync("sh", [INSTALLER, bundle, dest], { stdio: "pipe" }),
      /did not run/,
    );
    assert.equal(fs.existsSync(path.join(dest, "stackboard")), false);
  });
});

describe("the bundle carries what the installer reads", () => {
  it("stages packaging/macos, which nothing at runtime reads", () => {
    // `scripts/` is staged because the server spawns out of it; this one is
    // staged only so an installed `.app` — the only copy of this repo on a
    // packaged machine — has a template to render.
    const bundler = read(path.join(REPO, "scripts", "bundle-host.mjs"));
    const stage = /const STAGE = \[([\s\S]*?)\];/.exec(bundler)?.[1] ?? "";
    assert.ok(stage.includes('"packaging/macos"'), "packaging/macos is not in STAGE");
    assert.ok(stage.includes('"scripts"'), "scripts/ is not in STAGE — install-cli.sh would not ship");
  });
});

describe("the documented alternative installs the same file", () => {
  const readme = read(README);
  const installer = read(INSTALLER);

  // The one-line escape hatch for someone who will not run a script. It has to
  // agree with the script on all three of what, where and how.
  const oneLiner = /^\s*sudo install .*stackboard-launcher.*$/m.exec(readme)?.[0] ?? "";

  it("README carries a one-line `sudo install` alternative", () => {
    assert.notEqual(oneLiner, "", "README.md documents no `sudo install …` one-liner");
  });

  it("agrees with install-cli.sh on the mode and the destination", () => {
    assert.match(oneLiner, /-m 755/);
    assert.match(oneLiner, /\/usr\/local\/bin\/stackboard\b/);
    assert.match(installer, /install -m 755/);
    assert.match(installer, /STACKBOARD_CLI_DEST:-\/usr\/local\/bin/);
  });

  it("README names the script too", () => {
    assert.match(readme, /scripts\/install-cli\.sh/);
  });
});

describe("the app and the installer agree on where the launcher goes", () => {
  it("cli_install.dart names the same directory install-cli.sh defaults to", () => {
    // The app's offer is specifically about the default login PATH, and there is
    // exactly one writable directory on it. Two spellings of that is a button
    // that installs somewhere the promise does not cover.
    const dart = read(path.join(REPO, "flutter_client", "lib", "desktop", "cli_install.dart"));
    assert.match(dart, /const String cliInstallDir = '\/usr\/local\/bin';/);
    assert.match(read(INSTALLER), /STACKBOARD_CLI_DEST:-\/usr\/local\/bin/);
  });
});

describe("`stackboard logs` follows the bundle's redirected log directory", () => {
  it("resolves the directory through lib/paths.mjs and never joins its own", () => {
    // M3-F1 sends a bundle's `logs/` to `~/.stackboard/logs`, because an
    // installed `.app` is code-signed and a write into it breaks the signature.
    // A second `join(root, "logs")` anywhere in the CLI would show the wrong
    // file on exactly the machine this card is about.
    const cli = read(path.join(REPO, "cli", "stackboard.mjs"));
    assert.match(cli, /import \{ logsDir as resolveLogsDir \} from "\.\.\/lib\/paths\.mjs";/);
    assert.equal(
      [...cli.matchAll(/join\(\s*root\s*,\s*"logs"/g)].length,
      0,
      "the CLI joins its own logs directory somewhere — it must go through resolveLogsDir",
    );
  });
});
