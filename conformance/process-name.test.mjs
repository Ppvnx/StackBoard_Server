// The file a session is exec'd through so Activity Monitor says "StackBoard
// Sessions" — lib/process_name.mjs. The kernel's naming rule itself (file name,
// not title, not symlink) was measured by hand and is recorded in that file's
// header; this pins the link logic that depends on it.
import { after, describe, it } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdtempSync, readdirSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { HOST_PROCESS_NAME, SESSION_PROCESS_NAME, findOnPath, namedExec, sessionLinkDir } from "../lib/process_name.mjs";

describe("process_name", () => {
  const dir = mkdtempSync(join(tmpdir(), "sb-process-name-"));
  const bin = join(dir, "bin");
  const real = join(dir, "realbin");
  const machO = (tail) => Buffer.from([0xcf, 0xfa, 0xed, 0xfe, tail]);
  writeFileSync(real, machO(1));
  chmodSync(real, 0o755);
  after(() => rmSync(dir, { recursive: true, force: true }));

  // A shared link was re-pointed at whichever harness spawned last, so a live
  // Claude session's bundled grep (which re-execs its own path) ran agy.
  it("keeps one link per launcher command, so harnesses never share a path", () => {
    const a = sessionLinkDir(bin, "claude");
    const b = sessionLinkDir(bin, "/opt/tools/agy");
    assert.equal(a, join(bin, "claude"));
    assert.equal(b, join(bin, "agy"));
    const other = join(dir, "otherbin");
    writeFileSync(other, machO(2));
    chmodSync(other, 0o755);
    const la = namedExec(real, SESSION_PROCESS_NAME, a);
    const lb = namedExec(other, SESSION_PROCESS_NAME, b);
    assert.notEqual(la, lb);
    assert.equal(statSync(la).ino, statSync(real).ino, "spawning the other harness left this link alone");
    assert.equal(sessionLinkDir(bin, "we ird/../x"), join(bin, "x"));
  });

  it("execs through a hardlink carrying the name — same inode, no copy", () => {
    const named = namedExec(real, "Named Thing", bin);
    assert.equal(named, join(bin, "Named Thing"));
    assert.equal(statSync(named).ino, statSync(real).ino);
    assert.equal(namedExec(real, "Named Thing", bin), named, "a second spawn reuses the link");
  });

  it("resolves a symlink first: the link is to the binary, never to the symlink", () => {
    const alias = join(dir, "alias");
    symlinkSync(real, alias);
    assert.equal(statSync(namedExec(alias, "Via Alias", bin)).ino, statSync(real).ino);
  });

  it("follows an upgrade: a new binary under the same path replaces a stale link", () => {
    namedExec(real, "Upgraded", bin);
    rmSync(real);
    writeFileSync(real, machO(2)); // a new inode, as a brew upgrade or claude update leaves
    chmodSync(real, 0o755);
    assert.equal(statSync(namedExec(real, "Upgraded", bin)).ino, statSync(real).ino);
    assert.deepEqual(readdirSync(bin).filter((f) => f.startsWith("Upgraded.")), [], "no temp link left behind");
  });

  it("leaves a #! script alone — named after its interpreter anyway, and relative requires would break", () => {
    const script = join(dir, "script");
    writeFileSync(script, "#!/bin/sh\necho hi\n");
    chmodSync(script, 0o755);
    assert.equal(namedExec(script, "Scripted", bin), script);
  });

  it("falls back to the binary itself when the link cannot be made", () => {
    assert.equal(namedExec(join(dir, "missing"), "Nope", bin), join(dir, "missing"));
    assert.equal(namedExec(real, "Nope", "/dev/null/bin"), real);
  });

  it("findOnPath is `which`: first executable on PATH, a path is itself, else null", () => {
    writeFileSync(join(dir, "plain"), "x"); // present but not executable
    assert.equal(findOnPath("realbin", { PATH: `/nope:${dir}` }), real);
    assert.equal(findOnPath("plain", { PATH: dir }), null);
    assert.equal(findOnPath("/x/y", { PATH: "" }), "/x/y");
    assert.equal(findOnPath("absent", { PATH: dir }), null);
  });

  it("both names fit the kernel's 31-character cap", () => {
    for (const name of [HOST_PROCESS_NAME, SESSION_PROCESS_NAME]) assert.ok(name.length <= 31, name);
  });
});
