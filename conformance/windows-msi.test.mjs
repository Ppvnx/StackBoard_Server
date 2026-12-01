/**
 * M3-F7 (D4) — the Windows packaging configuration cannot drift from its doc.
 *
 * The `.msi` is the one artifact this project ships as CONFIGURATION ONLY:
 * `flutter build windows` needs Windows and Visual Studio, Flutter does not
 * cross-compile, and there is no Windows machine here by decision. Nothing can
 * compile `packaging/windows/StackBoard.wxs` on this machine, so the usual
 * safety net — it builds, therefore its paths resolve — does not exist.
 *
 * What replaces it is this: every payload path the `.wxs` names must be either
 * present in this repo or produced by a step `docs/windows-build.md` actually
 * documents, and every path that doc claims to produce must be one the `.wxs`
 * actually consumes. Both directions, because a one-way check rots — a stale
 * row in the doc reads exactly like a covered one.
 *
 * The same reasoning covers M3-F11's toast identity (D8): Windows attributes a
 * notification to an app user model id, and a non-packaged Win32 app has one
 * only because its Start-menu shortcut declares it. That id and the toast
 * activator CLSID are a SECOND copy of two constants in
 * `flutter_client/lib/push/desktop_notifications.dart`, and a mismatch is not an
 * error anywhere — Windows simply raises nothing. Both copies are compared here.
 *
 * It also holds the `stackboard://` registration to being ONE registration.
 * M2 committed `flutter_client/windows/stackboard-url-scheme.reg`, and the
 * `.wxs` re-authors that key as MSI resources rather than importing the file
 * (a `reg.exe import` cannot be rolled back on uninstall). That is a second
 * copy of the same three facts, so the two are compared here.
 *
 * Pure file reads — no WiX, no Flutter, no network, no board.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const WXS = path.join(REPO, "packaging", "windows", "StackBoard.wxs");
const DOC = path.join(REPO, "docs", "windows-build.md");
const REG = path.join(REPO, "flutter_client", "windows", "stackboard-url-scheme.reg");
const CMD = path.join(REPO, "packaging", "windows", "stackboard.cmd");
const DART_NOTIFICATIONS = path.join(REPO, "flutter_client", "lib", "push", "desktop_notifications.dart");

const read = (p) => fs.readFileSync(p, "utf8");
const IN_TREE = "committed in this repo";

/**
 * Is `rel` committed, as opposed to produced by a build?
 *
 * Asked of git rather than the filesystem on purpose: `dist/` is gitignored, so
 * `dist/host` is never "in the tree" — but it EXISTS on any machine that has run
 * `npm run macos`, which made this assertion pass on CI and fail for whoever had
 * built locally.
 */
function tracked(rel) {
  try {
    return execFileSync("git", ["ls-files", "--", rel], { cwd: REPO, encoding: "utf8" }).trim() !== "";
  } catch {
    return false; // no git (a tarball checkout) — treat everything as a product
  }
}

/** `\` is the separator in both files; compare on one spelling. */
const norm = (p) => p.trim().replace(/\\/g, "/").replace(/\/+$/, "");

/**
 * The `.wxs` with its own prose removed. The header explains the payload at
 * length and names these very paths, so parsing the raw file would let a
 * comment stand in for the configuration — the same reason
 * `scripts/check-url-scheme.sh` strips comments before reading a plist.
 */
function wxsBody() {
  return read(WXS).replace(/<!--[\s\S]*?-->/g, "");
}

/**
 * Every path the installer stages: `Source=` on a single file, `Include=` on a
 * harvested tree, with `<?define ?>` variables expanded and the `\**` wildcard
 * reduced to the directory it harvests.
 */
function payloadPaths() {
  const body = wxsBody();
  const defines = new Map();
  for (const [, name, value] of body.matchAll(/<\?define\s+(\w+)\s*=\s*"([^"]*)"\s*\?>/g))
    defines.set(name, value);

  const out = [];
  for (const [, raw] of body.matchAll(/\b(?:Source|Include)\s*=\s*"([^"]*)"/g)) {
    const expanded = raw.replace(/\$\((?:var\.)?(\w+)\)/g, (whole, name) => {
      assert.ok(defines.has(name), `${raw} references undefined preprocessor variable ${whole}`);
      return defines.get(name);
    });
    assert.ok(!expanded.includes("$("), `unexpanded variable left in ${expanded}`);
    out.push(norm(expanded.replace(/[\\/]\*\*$/, "")));
  }
  return out;
}

/** The `| path | produced by |` rows of the doc's payload table. */
function docPayloadTable() {
  const rows = new Map();
  for (const line of read(DOC).split("\n")) {
    const m = /^\|\s*`([^`]+)`\s*\|\s*([^|]+?)\s*\|\s*$/.exec(line);
    if (m) rows.set(norm(m[1]), m[2].trim());
  }
  return rows;
}

/** The doc split into its `## ` sections, heading text → body. */
function docSections() {
  const sections = new Map();
  let heading = null;
  let body = [];
  for (const line of read(DOC).split("\n")) {
    const m = /^##\s+(.*?)\s*$/.exec(line);
    if (m) {
      if (heading) sections.set(heading, body.join("\n"));
      heading = m[1];
      body = [];
    } else if (heading) body.push(line);
  }
  if (heading) sections.set(heading, body.join("\n"));
  return sections;
}

describe("the .wxs payload", () => {
  it("parses — the files exist and the parser finds every reference", () => {
    for (const p of [WXS, DOC, REG, CMD]) assert.ok(fs.existsSync(p), `${p} is missing`);
    // Pinned, so a regex that silently stops matching fails here rather than
    // turning every assertion below into a vacuous pass over an empty list.
    assert.deepEqual(payloadPaths().sort(), [
      "dist/host",
      "flutter_client/build/windows/x64/runner/Release",
      "packaging/windows/stackboard.cmd",
    ]);
  });

  it("stages the three things D4 names — the runner, the host, the CLI", () => {
    const paths = payloadPaths();
    assert.ok(
      paths.some((p) => p.includes("flutter_client/build/windows")),
      "no Flutter Windows runner in the payload",
    );
    assert.ok(paths.includes("dist/host"), "the bundled host is not staged — D2's promise dies on Windows");
    assert.ok(paths.includes("packaging/windows/stackboard.cmd"), "no `stackboard` launcher in the payload");
  });

  it("names every payload path in the doc's table, and nothing it does not stage", () => {
    const staged = new Set(payloadPaths());
    const documented = docPayloadTable();
    assert.deepEqual([...documented.keys()].sort(), [...staged].sort());
  });
});

describe("payload ↔ docs/windows-build.md", () => {
  it("resolves each payload path to the tree or to a documented step", () => {
    const table = docPayloadTable();
    const sections = docSections();
    let produced = 0;

    for (const [payload, producer] of table) {
      const committed = tracked(payload);
      if (producer === IN_TREE) {
        assert.ok(committed, `${payload} is claimed as "${IN_TREE}" but is not in the tree`);
        continue;
      }
      // A build product: the doc must carry a real section that produces it.
      assert.equal(committed, false, `${payload} is committed — its row should read "${IN_TREE}"`);
      assert.ok(
        sections.has(producer),
        `${payload} cites step "${producer}", which is not a ## heading in docs/windows-build.md`,
      );
      const body = sections.get(producer);
      assert.ok(
        norm(body).includes(payload),
        `step "${producer}" never mentions ${payload} — it cannot be the step that produces it`,
      );
      assert.ok(
        /```[\s\S]*?```/.test(body),
        `step "${producer}" documents no commands — D4 requires the literal sequence`,
      );
      produced++;
    }

    assert.ok(produced >= 2, "both build products must be documented steps");
  });

  it("records the honesty clause — unbuilt, unverified", () => {
    const doc = read(DOC).toLowerCase();
    assert.ok(doc.includes("unbuilt"), "the doc must state the artifact is unbuilt");
    assert.ok(doc.includes("unverified"), "the doc must state the artifact is unverified");
    assert.ok(
      /never been built|never run|never observed/.test(doc),
      "the doc must say plainly that this project did not build or run it",
    );
  });

  it("names the prerequisites the bundle deliberately does not carry", () => {
    // Read out of the prerequisites section as LIST ITEMS, not by grepping the
    // whole doc: `claude` and `gh` also appear in the prose explaining why they
    // are not bundled, and a passing mention there is not a prerequisite list.
    const section = docSections().get("2. Prerequisites");
    assert.ok(section, "docs/windows-build.md has no `## 2. Prerequisites` section");
    const bullets = section.split("\n").filter((l) => /^\s*[-*]\s/.test(l));
    for (const tool of ["claude", "git", "gh", "jq"]) {
      assert.ok(
        bullets.some((l) => l.includes(`\`${tool}\``)),
        `docs/windows-build.md does not list \`${tool}\` as a machine prerequisite`,
      );
    }
    for (const build of ["Visual Studio", "WiX", "3.44.9"])
      assert.ok(section.includes(build), `the prerequisites never name ${build}`);
  });
});

describe("the stackboard:// registration is declared once", () => {
  // What actually registers a scheme on Windows, per scripts/check-url-scheme.sh:
  // the class key, the `URL Protocol` marker, and an open command passing `%1`.
  const body = wxsBody();

  it("re-authors M2's key rather than shipping a second mechanism", () => {
    assert.ok(
      !payloadPaths().some((p) => p.endsWith(".reg")),
      "the .reg is a payload file — a reg.exe import cannot be rolled back on uninstall",
    );
    assert.ok(!/CustomAction/i.test(body), "a custom action registers the scheme outside MSI's control");
  });

  it("declares the same class key the .reg declares", () => {
    const reg = read(REG).replace(/^[ \t]*;.*$/gm, "");
    const regKey = /\[HK[^\]]*\\Classes\\(\w+)\]/.exec(reg)?.[1];
    assert.equal(regKey, "stackboard", "the .reg no longer declares the stackboard class key");
    // Root and Key together: the Start-menu component also writes HKCU, so a
    // loose `Root="HKCU"` anywhere would still pass with the scheme on HKLM.
    assert.ok(
      new RegExp(`Root="HKCU"\\s+Key="Software\\\\Classes\\\\${regKey}"`).test(body),
      `the .wxs does not author HKCU\\Software\\Classes\\${regKey} — it has drifted from ${path.basename(REG)}`,
    );
  });

  it("carries the marker and the open command, with %1 reaching the executable", () => {
    assert.ok(/Name="URL Protocol"/.test(body), 'without the "URL Protocol" marker Windows routes nothing');
    const open = /Key="shell\\open\\command"[^>]*Value="([^"]*)"/.exec(body);
    assert.ok(open, "the .wxs has no shell\\open\\command — nothing would be launched");
    assert.ok(open[1].includes("StackBoard.exe"), "the open command does not launch StackBoard.exe");
    assert.ok(open[1].includes("%1"), "the open command drops the URL — Slack's token fragment never arrives");
    assert.ok(
      open[1].includes("[INSTALLFOLDER]"),
      "the open command must resolve the install location, not the .reg's placeholder path",
    );
  });
});

describe("the stackboard.cmd launcher", () => {
  const cmd = read(CMD);

  it("runs the bundle's own Node against the bundle's own CLI", () => {
    assert.ok(cmd.includes("%~dp0host\\bin\\node.exe"), "the launcher must name the bundled node.exe");
    assert.ok(cmd.includes("%~dp0host\\cli\\stackboard.mjs"), "the launcher must name the bundled CLI entry");
    assert.ok(/%\*/.test(cmd), "the launcher drops its arguments — `stackboard stop` would do nothing");
  });

  it("never resolves `node` from PATH", () => {
    // The machine may have no Node, or an odd major, on which better-sqlite3
    // and node-pty both fail to load. Only the bundled binary is ABI-matched.
    const code = cmd
      .split("\n")
      .filter((l) => !/^\s*(rem\b|@echo\b|::)/i.test(l))
      .join("\n");
    assert.ok(!/(^|[\s"])node(\.exe)?[\s"]/.test(code.replace(/%~dp0host\\bin\\node\.exe/g, "")),
      "the launcher resolves a bare `node` — it must only use the bundled binary");
  });

  it("matches the entry point bundle.json names", () => {
    // scripts/bundle-host.mjs writes `entry: "cli/stackboard.mjs"`; the Windows
    // staging in the doc writes the same. A launcher pointing elsewhere would
    // work until the layout moved and then fail on the user's machine only.
    assert.ok(cmd.includes("cli\\stackboard.mjs"));
    assert.ok(read(DOC).includes("cli/stackboard.mjs"), "the doc's bundle.json must name the same entry");
  });
});

describe("the toast identity is declared once", () => {
  // What actually makes a Win32 toast appear: the shortcut carries the same app
  // user model id the app initialises the plugin with, and the same activation
  // CLSID the plugin registers its click callback under. Either half wrong and
  // notifications are silently absent — there is no failing call to notice.
  const body = wxsBody();
  const dart = read(DART_NOTIFICATIONS);

  /** A `const String name = '...';` declaration's value. */
  const dartConst = (name) =>
    new RegExp(`const\\s+String\\s+${name}\\s*=\\s*'([^']+)'`).exec(dart)?.[1];

  /** A `<ShortcutProperty Key="..." Value="..."/>` value, whitespace-tolerant. */
  const shortcutProperty = (key) =>
    new RegExp(`Key="${key}"[\\s\\S]{0,80}?Value="([^"]*)"`).exec(body)?.[1];

  it("declares the app user model id on the Start-menu shortcut", () => {
    const declared = shortcutProperty("System.AppUserModel.ID");
    assert.ok(
      declared,
      "the shortcut carries no System.AppUserModel.ID — Windows raises no toast for an app without one",
    );
    assert.equal(
      declared,
      dartConst("windowsAppUserModelId"),
      "the installer and the client disagree about this app's identity",
    );
  });

  it("declares the toast activator CLSID the plugin registers", () => {
    const declared = shortcutProperty("System.AppUserModel.ToastActivatorCLSID");
    assert.ok(declared, "the shortcut carries no ToastActivatorCLSID — a clicked toast reaches nothing");
    const guid = dartConst("windowsActivationGuid");
    assert.ok(guid, "flutter_client/lib/push/desktop_notifications.dart declares no windowsActivationGuid");
    // The shell wants it braced; the plugin's `isValidGuid` wants it bare.
    assert.equal(declared, `{${guid}}`);
  });
});
