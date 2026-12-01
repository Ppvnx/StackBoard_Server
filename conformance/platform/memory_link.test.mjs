/**
 * D18 / D20 — both branches of the Claude auto-memory link, asserted on macOS.
 *
 * `lib/memory.ts` shares a repo's `~/.claude/projects/<repo>/memory` across
 * every worktree by linking each worktree's project dir at the canonical one.
 * On Windows that link has to be a directory junction, because a symlink there
 * needs Developer Mode or elevation and a default install has neither.
 *
 * Everything below runs against a scratch dir built and torn down here — the
 * user's real `~/.claude` tree is never read or written. Two things make the
 * win32 branch assertable without a Windows machine: the platform is an
 * ARGUMENT, and `path.win32` is available on every platform, so the Windows
 * path comparison executes for real rather than being taken on trust.
 *
 * What macOS cannot prove is the kernel half — that a junction is created and
 * that libuv reports it as a symlink. Node ignores `symlinkSync`'s type
 * argument off Windows, so `"junction"` here yields an ordinary symlink. That
 * is exactly why this file asserts detection is IDENTICAL for both fsTypes the
 * resolver can return: whichever link the kernel ends up making, one code path
 * classifies it.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, describe, it } from "node:test";
import { dirLinkKind, dirLinkState } from "../../lib/platform/memory_link.mjs";

const scratch = fs.mkdtempSync(path.join(os.tmpdir(), "sb-memory-link-"));
after(() => fs.rmSync(scratch, { recursive: true, force: true }));

// A fresh sub-scratch per case, so one case's leftovers can't decide another's.
let n = 0;
const caseDir = () => {
  const dir = path.join(scratch, `c${n++}`);
  fs.mkdirSync(dir);
  return dir;
};

describe("dirLinkKind — which link the platform can actually make", () => {
  it("picks a symlink on darwin", () => {
    assert.deepEqual(dirLinkKind("darwin"), { kind: "symlink", fsType: "dir" });
  });

  it("picks a symlink on linux too", () => {
    assert.deepEqual(dirLinkKind("linux"), { kind: "symlink", fsType: "dir" });
  });

  it("picks a directory junction on win32 — no Developer Mode, no elevation", () => {
    assert.deepEqual(dirLinkKind("win32"), { kind: "junction", fsType: "junction" });
  });

  it("returns fsType values fs.symlinkSync accepts, and links that resolve", () => {
    for (const platform of ["darwin", "win32"]) {
      const dir = caseDir();
      const canonical = path.join(dir, "canonical");
      const link = path.join(dir, "worktree");
      fs.mkdirSync(path.join(canonical, "memory"), { recursive: true });
      fs.symlinkSync(canonical, link, dirLinkKind(platform).fsType);
      // The point of the whole feature: memory written on one side is readable
      // through the link from the other.
      fs.writeFileSync(path.join(canonical, "memory", "MEMORY.md"), "shared");
      assert.equal(fs.readFileSync(path.join(link, "memory", "MEMORY.md"), "utf8"), "shared");
    }
  });
});

describe("dirLinkState — the four states, over both link kinds", () => {
  // Every state is asserted once per fsType the resolver can hand out, so the
  // classifier is proven kind-agnostic rather than symlink-only.
  for (const { kind, fsType } of [dirLinkKind("darwin"), dirLinkKind("win32")]) {
    describe(`link created as ${kind} (fsType ${fsType})`, () => {
      it("missing — nothing at the worktree path", () => {
        const dir = caseDir();
        const canonical = path.join(dir, "canonical");
        fs.mkdirSync(canonical);
        assert.deepEqual(dirLinkState("darwin", path.join(dir, "worktree"), canonical), {
          state: "missing",
        });
      });

      it("real_dir — an isolated directory the agent already wrote into", () => {
        const dir = caseDir();
        const canonical = path.join(dir, "canonical");
        const worktree = path.join(dir, "worktree");
        fs.mkdirSync(canonical);
        fs.mkdirSync(worktree);
        assert.deepEqual(dirLinkState("darwin", worktree, canonical), { state: "real_dir" });
      });

      it("symlink_correct — linked at the canonical dir", () => {
        const dir = caseDir();
        const canonical = path.join(dir, "canonical");
        const worktree = path.join(dir, "worktree");
        fs.mkdirSync(canonical);
        fs.symlinkSync(canonical, worktree, fsType);
        assert.deepEqual(dirLinkState("darwin", worktree, canonical), {
          state: "symlink_correct",
          linkTarget: canonical,
        });
      });

      it("symlink_wrong — linked somewhere else", () => {
        const dir = caseDir();
        const canonical = path.join(dir, "canonical");
        const other = path.join(dir, "other");
        const worktree = path.join(dir, "worktree");
        fs.mkdirSync(canonical);
        fs.mkdirSync(other);
        fs.symlinkSync(other, worktree, fsType);
        assert.deepEqual(dirLinkState("darwin", worktree, canonical), {
          state: "symlink_wrong",
          linkTarget: other,
        });
      });

      it("symlink_wrong, not missing — a link whose target was deleted", () => {
        // `exists` follows the link and would call this "missing"; the caller
        // would then try to create a link that is already there and hit EEXIST.
        const dir = caseDir();
        const canonical = path.join(dir, "canonical");
        const gone = path.join(dir, "gone");
        const worktree = path.join(dir, "worktree");
        fs.mkdirSync(canonical);
        fs.mkdirSync(gone);
        fs.symlinkSync(gone, worktree, fsType);
        fs.rmdirSync(gone);
        assert.equal(dirLinkState("darwin", worktree, canonical).state, "symlink_wrong");
      });
    });
  }
});

describe("dirLinkState — how paths compare per platform", () => {
  // A junction's readlink output comes back from the filesystem, not from us.
  // Windows paths are case-insensitive, so a byte-exact compare would call a
  // perfectly good junction `symlink_wrong` — and the repair for that state is
  // delete-and-recreate, every single time.
  const differingCase = () => {
    const dir = caseDir();
    const canonical = path.join(dir, "Canonical");
    const worktree = path.join(dir, "worktree");
    fs.mkdirSync(canonical);
    fs.symlinkSync(canonical, worktree, "dir");
    return { worktree, asked: path.join(dir, "canonical") };
  };

  it("win32 folds case — a junction differing only in case is correct", () => {
    const { worktree, asked } = differingCase();
    assert.equal(dirLinkState("win32", worktree, asked).state, "symlink_correct");
  });

  it("darwin stays byte-exact — macOS behaviour is unchanged by this card", () => {
    const { worktree, asked } = differingCase();
    assert.equal(dirLinkState("darwin", worktree, asked).state, "symlink_wrong");
  });

  it("win32 still rejects a genuinely different target", () => {
    const dir = caseDir();
    const canonical = path.join(dir, "canonical");
    const other = path.join(dir, "other");
    const worktree = path.join(dir, "worktree");
    fs.mkdirSync(canonical);
    fs.mkdirSync(other);
    fs.symlinkSync(other, worktree, "junction");
    assert.equal(dirLinkState("win32", worktree, canonical).state, "symlink_wrong");
  });
});
