/**
 * M3-F5 (D3) — what decides the macOS `.dmg`'s signature, and what documents it.
 *
 * `scripts/package-macos.mjs` needs a Developer ID identity, a `flutter build`,
 * a 1 GB host bundle and Apple's notary service to do its job, none of which
 * belongs in `npm test`. What CAN rot without any of them is the handful of
 * decisions the script makes before it shells out, and each has a direction it
 * fails in:
 *
 *   the identity      — `Apple Distribution` and `Apple Development` are both on
 *                       this machine and neither can be notarized. Picking one
 *                       of them as if it were a Developer ID would produce an
 *                       artifact that signs, uploads and is REJECTED, which is a
 *                       failure twenty minutes downstream of the mistake.
 *   the Mach-O walk   — an executable the walk misses is not a warning; the
 *                       notary service rejects the whole submission for one
 *                       unsigned binary. `node-pty` ships ELF and PE prebuilds
 *                       beside its Mach-O one, so the discriminator is the magic
 *                       and never the extension.
 *   the signing order — codesign seals a bundle over what is already inside it,
 *                       so anything signed after its container silently
 *                       invalidates that container's seal.
 *   the entitlements  — one Hardened Runtime exception is one concession, and
 *                       the card's rule is a reason per line. The reason lives
 *                       in docs/macos-packaging.md, so a key added here without
 *                       one fails this suite rather than a review.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, before, describe, it } from "node:test";

import {
  chooseIdentity,
  collectSignables,
  escapingLinks,
  isMachOMagic,
  parseIdentities,
  readNotaryCredentials,
  signingOrder,
} from "../scripts/package-macos.mjs";
import { selfContain } from "../scripts/bundle-host.mjs";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const ENTITLEMENTS = path.join(REPO, "packaging", "macos", "host.entitlements");
const DOC = path.join(REPO, "docs", "macos-packaging.md");
const APP_ENTITLEMENTS = path.join(REPO, "flutter_client", "macos", "Runner", "Release.entitlements");

/** `security find-identity -v -p codesigning`, as this machine really prints it. */
const REAL_OUTPUT = `  1) 0123456789ABCDEF0123456789ABCDEF01234567 "Apple Distribution: Jane Doe (TEAM123456)"
  2) FEDCBA9876543210FEDCBA9876543210FEDCBA98 "Apple Development: Created via API (APIDEV0001)"
     2 valid identities found`;

describe("the signing identity", () => {
  it("reads every identity out of find-identity's output", () => {
    const found = parseIdentities(REAL_OUTPUT);
    assert.equal(found.length, 2);
    assert.equal(found[0].sha1, "0123456789ABCDEF0123456789ABCDEF01234567");
    assert.equal(found[0].name, "Apple Distribution: Jane Doe (TEAM123456)");
    // The trailing "2 valid identities found" is not an identity.
    assert.ok(found.every((i) => /^[0-9A-F]{40}$/.test(i.sha1)));
  });

  it("prefers Developer ID over everything else, wherever it is listed", () => {
    const withDevId = `  1) AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA "Apple Distribution: Jane Doe (TEAM123456)"
  2) BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB "Developer ID Application: Jane Doe (TEAM123456)"`;
    assert.equal(chooseIdentity(withDevId), "Developer ID Application: Jane Doe (TEAM123456)");
  });

  it("falls back to Apple Distribution — a real Team ID, and not notarizable", () => {
    assert.equal(chooseIdentity(REAL_OUTPUT), "Apple Distribution: Jane Doe (TEAM123456)");
  });

  it("never picks a development certificate", () => {
    const devOnly = `  1) CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC "Apple Development: Created via API (APIDEV0001)"`;
    assert.equal(chooseIdentity(devOnly), "-");
    assert.equal(chooseIdentity(""), "-");
  });
});

describe("finding the code to sign", () => {
  it("recognises Mach-O by magic, in both widths and both byte orders", () => {
    for (const magic of [0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe, 0xcafebabe, 0xbebafeca]) {
      const buf = Buffer.alloc(4);
      buf.writeUInt32BE(magic, 0);
      assert.ok(isMachOMagic(buf), magic.toString(16));
    }
  });

  it("rejects what node-pty ships beside its Mach-O prebuilds", () => {
    assert.equal(isMachOMagic(Buffer.from([0x7f, 0x45, 0x4c, 0x46])), false, "ELF (linux prebuild)");
    assert.equal(isMachOMagic(Buffer.from("MZ\x90\x00", "binary")), false, "PE (win32 prebuild)");
    assert.equal(isMachOMagic(Buffer.from("#!/b")), false, "a shell script");
    assert.equal(isMachOMagic(Buffer.from("{}")), false, "too short to have a magic");
  });

  it("signs nested code before what encloses it", () => {
    const app = "/d/StackBoard.app";
    const order = signingOrder([
      app,
      `${app}/Contents/Frameworks/FlutterMacOS.framework`,
      `${app}/Contents/Frameworks/FlutterMacOS.framework/Versions/A/FlutterMacOS`,
      `${app}/Contents/Resources/host/bin/node`,
    ]);
    assert.equal(order.at(-1), app, "the app is sealed last");
    assert.ok(
      order.indexOf(`${app}/Contents/Frameworks/FlutterMacOS.framework/Versions/A/FlutterMacOS`) <
        order.indexOf(`${app}/Contents/Frameworks/FlutterMacOS.framework`),
      "a framework's binary is signed before the framework",
    );
  });

  it("walks a tree by content, never by name, and never through a symlink", (t) => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "sb-macho-"));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    const machO = Buffer.alloc(8);
    machO.writeUInt32BE(0xfeedfacf, 0);

    fs.mkdirSync(path.join(root, "Contents/Frameworks/App.framework/Versions/A"), { recursive: true });
    fs.mkdirSync(path.join(root, "Contents/Resources/host/prebuilds"), { recursive: true });
    // No extension at all, and it must still be found.
    fs.writeFileSync(path.join(root, "Contents/Resources/host/node"), machO);
    fs.writeFileSync(path.join(root, "Contents/Frameworks/App.framework/Versions/A/App"), machO);
    // A `.node` that is an ELF — node-pty's linux prebuild, which must NOT be.
    fs.writeFileSync(path.join(root, "Contents/Resources/host/prebuilds/pty.node"), Buffer.from([0x7f, 0x45, 0x4c, 0x46]));
    fs.writeFileSync(path.join(root, "Contents/Resources/host/README.md"), "prose");
    fs.symlinkSync("A", path.join(root, "Contents/Frameworks/App.framework/Versions/Current"));

    const found = collectSignables(root).map((p) => path.relative(root, p) || ".");
    assert.deepEqual(found.filter((p) => p.includes("prebuilds")), []);
    assert.deepEqual(found.filter((p) => p.endsWith("README.md")), []);
    assert.deepEqual(found.filter((p) => p.endsWith("Current")), []);
    assert.ok(found.includes("Contents/Resources/host/node"));
    assert.ok(found.includes("Contents/Frameworks/App.framework"));
    assert.equal(found.at(-1), ".", "the root bundle is signed last");
  });
});

describe("what makes the staged host signable at all", () => {
  it("leaves no link pointing out of the bundle, and copies in what one named", (t) => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-selfcontain-"));
    t.after(() => fs.rmSync(tmp, { recursive: true, force: true }));
    const repo = path.join(tmp, "repo");
    const out = path.join(tmp, "host");
    fs.mkdirSync(path.join(repo, "docs"), { recursive: true });
    fs.mkdirSync(path.join(repo, "public"), { recursive: true });
    fs.writeFileSync(path.join(repo, "docs", "index.html"), "<h1>the doc site</h1>");
    // The repo has the link too — this is what is staged, and following it in
    // the repo is how the bundle learns what the file should have contained.
    fs.symlinkSync("../docs/index.html", path.join(repo, "public", "index.html"));
    fs.mkdirSync(path.join(out, "public"), { recursive: true });
    fs.mkdirSync(path.join(out, ".next", "node_modules"), { recursive: true });
    fs.mkdirSync(path.join(out, "node_modules", "better-sqlite3"), { recursive: true });

    // Turbopack's resolution for a serverExternalPackage. Relative, resolves
    // INSIDE the staged tree, and must survive untouched — dereferencing it
    // would duplicate the package, and rewriting it absolutely is the bug that
    // made the bundle unsignable.
    fs.symlinkSync("../../node_modules/better-sqlite3", path.join(out, ".next/node_modules/better-sqlite3-abc"));
    // `public/index.html -> ../docs/index.html`, where `docs/` is not staged.
    fs.symlinkSync("../docs/index.html", path.join(out, "public/index.html"));

    selfContain(out, repo);

    assert.equal(fs.lstatSync(path.join(out, ".next/node_modules/better-sqlite3-abc")).isSymbolicLink(), true);
    assert.equal(fs.lstatSync(path.join(out, "public/index.html")).isSymbolicLink(), false);
    assert.equal(fs.readFileSync(path.join(out, "public/index.html"), "utf8"), "<h1>the doc site</h1>");
    assert.deepEqual(escapingLinks(out), []);
  });
});

describe("the notary credentials", () => {
  it("reads the same chmod-600 file scripts/ios-release.sh does, $HOME and all", (t) => {
    const home = fs.mkdtempSync(path.join(os.tmpdir(), "sb-notary-"));
    t.after(() => fs.rmSync(home, { recursive: true, force: true }));
    const keys = path.join(home, ".appstoreconnect", "private_keys");
    fs.mkdirSync(keys, { recursive: true });
    fs.writeFileSync(path.join(keys, "AuthKey_TEST12345.p8"), "-----BEGIN PRIVATE KEY-----\n");
    const config = path.join(home, ".ppvnx-ios.env");
    fs.writeFileSync(
      config,
      "# a comment\nASC_KEY_ID=TEST12345\nASC_ISSUER_ID=69a6de8e-0000\n" +
        'ASC_KEY_PATH="$HOME/.appstoreconnect/private_keys/AuthKey_TEST12345.p8"\nASC_TEAM_ID=TEAM123456\n',
    );
    const creds = readNotaryCredentials({ STACKBOARD_IOS_ENV: config }, home);
    assert.equal(creds.error, undefined);
    assert.equal(creds.keyId, "TEST12345");
    assert.equal(creds.issuer, "69a6de8e-0000");
    assert.equal(creds.keyPath, path.join(keys, "AuthKey_TEST12345.p8"));
  });

  it("names what is missing instead of throwing — a skipped notarization is an outcome", () => {
    const absent = readNotaryCredentials({ STACKBOARD_IOS_ENV: "/nope/.ppvnx-ios.env" }, "/nope");
    assert.match(absent.error, /missing App Store Connect config/);
  });
});

describe("the host's Hardened Runtime exceptions", () => {
  const keys = () => [
    ...fs.readFileSync(ENTITLEMENTS, "utf8").matchAll(/<key>([^<]+)<\/key>/g),
  ].map((m) => m[1]);

  it("grants exactly the one that was measured to be required", () => {
    assert.deepEqual(keys(), ["com.apple.security.cs.allow-jit"]);
  });

  it("has a reason per line in docs/macos-packaging.md", () => {
    const doc = fs.readFileSync(DOC, "utf8");
    for (const key of keys()) assert.ok(doc.includes(key), `${key} is granted but not explained in ${path.basename(DOC)}`);
  });

  it("writes its reasons the way AMFI can parse — codesign is stricter than plutil", () => {
    // `plutil -lint` accepts an XML comment containing a `-` `-` pair; the
    // parser codesign hands the file to does not, and answers
    // "AMFIUnserializeXML: syntax error near line N" with no hint that a COMMENT
    // is what broke it. Both plists this script signs with are checked, because
    // the app's is Xcode's file and Xcode never passes it through this path.
    for (const file of [ENTITLEMENTS, APP_ENTITLEMENTS]) {
      for (const [, body] of fs.readFileSync(file, "utf8").matchAll(/<!--([\s\S]*?)-->/g))
        assert.ok(!body.includes("--"), `${path.basename(file)}: a "--" inside an XML comment fails codesign`);
    }
  });
});
