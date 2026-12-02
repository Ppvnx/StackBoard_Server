/**
 * D21 — both branches of mkcert's CAROOT, asserted on macOS.
 *
 * Found by M0-F23's startup sweep: `stackboard start --https` resolved mkcert's
 * root CA on two independent paths and both hard-coded the macOS location.
 *
 * The macOS assertions matter more than the Windows ones here. The PRD allows
 * this phase exactly ONE deliberate macOS behaviour change (python3 resolution),
 * so the darwin branch must come out byte-identical to the expression it
 * replaced — that is what the first test pins, against a literal copy of the old
 * code rather than against the resolver's own idea of itself.
 *
 * Pure path resolution: no I/O, no network, no spawns.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import { mkcertRootCa } from "../../lib/platform/mkcert.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const stripComments = (src) =>
  src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

describe("mkcert root CA — the darwin branch is unchanged", () => {
  it("resolves exactly what the replaced expression resolved", () => {
    // A literal copy of the code that shipped before this card, kept here on
    // purpose: comparing the resolver to itself would prove nothing.
    const before = path.join(os.homedir(), "Library/Application Support/mkcert/rootCA.pem");
    assert.equal(mkcertRootCa("darwin", process.env, os.homedir()), before);
  });

  it("ignores XDG_DATA_HOME on darwin, where real mkcert would honour it", () => {
    // A known, deliberate divergence — matching mkcert here would be a macOS
    // behaviour change this phase does not get to make. Recorded in
    // docs/flutter_design.md rather than silently fixed.
    assert.equal(
      mkcertRootCa("darwin", { XDG_DATA_HOME: "/somewhere/else" }, "/Users/jane"),
      "/Users/jane/Library/Application Support/mkcert/rootCA.pem"
    );
  });
});

describe("mkcert root CA — the win32 branch", () => {
  it("resolves under %LocalAppData%, naming no POSIX path", () => {
    const win = mkcertRootCa("win32", { LOCALAPPDATA: "C:\\Users\\robin\\AppData\\Local" }, "C:\\Users\\robin");
    assert.equal(win, "C:\\Users\\robin\\AppData\\Local\\mkcert\\rootCA.pem");
    assert.doesNotMatch(win, /Library\/Application Support/);
    assert.doesNotMatch(win, /\//, "a Windows path must not carry POSIX separators");
  });

  it("falls back to the default LocalAppData when the variable is unset", () => {
    assert.equal(
      mkcertRootCa("win32", {}, "C:\\Users\\robin"),
      "C:\\Users\\robin\\AppData\\Local\\mkcert\\rootCA.pem"
    );
  });
});

describe("mkcert root CA — the other unix branch", () => {
  it("uses ~/.local/share on linux, not the macOS location", () => {
    assert.equal(mkcertRootCa("linux", {}, "/home/robin"), "/home/robin/.local/share/mkcert/rootCA.pem");
  });

  it("honours XDG_DATA_HOME on linux, as mkcert does", () => {
    assert.equal(
      mkcertRootCa("linux", { XDG_DATA_HOME: "/home/robin/.data" }, "/home/robin"),
      "/home/robin/.data/mkcert/rootCA.pem"
    );
  });
});

describe("the overrides win, on every platform", () => {
  it("CAROOT — mkcert's own override — redirects the directory", () => {
    assert.equal(mkcertRootCa("darwin", { CAROOT: "/opt/ca" }, "/Users/jane"), "/opt/ca/rootCA.pem");
  });

  it("MKCERT_ROOT — StackBoard's full-path override — beats everything", () => {
    for (const platform of ["darwin", "win32", "linux"])
      assert.equal(
        mkcertRootCa(platform, { MKCERT_ROOT: "/custom/rootCA.pem", CAROOT: "/ignored" }, "/h"),
        "/custom/rootCA.pem"
      );
  });
});

describe("both call sites go through the resolver", () => {
  for (const rel of ["lib/lanHttps.ts", "scripts/https-proxy.mjs"]) {
    it(`${rel} reads process.platform once and passes it in`, () => {
      const code = stripComments(fs.readFileSync(path.join(REPO_ROOT, rel), "utf8"));
      assert.match(code, /mkcertRootCa\(\s*process\.platform/);
    });

    it(`${rel} keeps no hard-coded macOS CA path of its own`, () => {
      const code = stripComments(fs.readFileSync(path.join(REPO_ROOT, rel), "utf8"));
      assert.doesNotMatch(code, /Library\/Application Support/);
    });
  }
});
