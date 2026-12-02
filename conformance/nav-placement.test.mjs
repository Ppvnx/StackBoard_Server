// `settings.nav_placement` — the one map that says where each page goes, and
// the migration off the two keys it replaced.
//
// Host-free: `lib/nav_placement.mjs` is a pure leaf, so this needs no board, no
// server and no SQLite. It is here because the migration's failure mode is
// silent AND permanent — the next settings write rewrites the whole object, so
// an entry this drops is not left behind in the file to be migrated again.
import assert from "node:assert/strict";
import { describe, it } from "node:test";

import { normalizeNavPlacement } from "../lib/nav_placement.mjs";

describe("nav_placement", () => {
  it("is {} for a settings file that has never said anything about navigation", () => {
    // Which is the stock layout: every page sits where `shell/nav.dart` ships it.
    assert.deepEqual(normalizeNavPlacement({}), {});
  });

  it("keeps the three valid placements and drops anything else", () => {
    assert.deepEqual(
      normalizeNavPlacement({
        nav_placement: {
          "/stats": "toolbox",
          "/meetings": "hidden",
          "/prs": "sidebar",
          "custom:wiki": "toolbox",
          "/bogus": "somewhere",
          "/nope": 3,
        },
      }),
      {
        "/stats": "toolbox",
        "/meetings": "hidden",
        "/prs": "sidebar",
        "custom:wiki": "toolbox",
      }
    );
  });

  it("does not interpret the page ids — only the client has that vocabulary", () => {
    // An id this build has never heard of is stored as written. The host renders
    // no navigation, so it is in no position to call one wrong, and dropping it
    // would silently lose the placement of a page a NEWER client knows about.
    assert.deepEqual(normalizeNavPlacement({ nav_placement: { "/from-the-future": "hidden" } }), {
      "/from-the-future": "hidden",
    });
  });

  it("migrates nav_moved: a built-in pushed into the Toolbox", () => {
    assert.deepEqual(normalizeNavPlacement({ nav_moved: ["/stats", "/cron"] }), {
      "/stats": "toolbox",
      "/cron": "toolbox",
    });
  });

  it("migrates toolbox_promoted: a sub-tab pulled onto the sidebar", () => {
    // Six sub-tab ids became their own slug; `scheduled` and `tools` took the
    // route of a screen that already existed, and are the two that must be
    // mapped rather than prefixed.
    assert.deepEqual(
      normalizeNavPlacement({ toolbox_promoted: ["chat", "utilities", "scheduled", "tools"] }),
      {
        "/chat": "sidebar",
        "/utilities": "sidebar",
        "/todos": "sidebar",
        "/tool-calls": "sidebar",
      }
    );
  });

  it("migrates both at once, which is the real file", () => {
    assert.deepEqual(
      normalizeNavPlacement({ nav_moved: ["/stats"], toolbox_promoted: ["terminal"] }),
      { "/stats": "toolbox", "/terminal": "sidebar" }
    );
  });

  it("prefers nav_placement over the legacy keys once it exists", () => {
    // The migration is a one-shot: a file carrying both has already been
    // through it, and the stale keys must not resurrect a layout the user has
    // since changed.
    assert.deepEqual(
      normalizeNavPlacement({
        nav_placement: { "/stats": "sidebar" },
        nav_moved: ["/stats"],
        toolbox_promoted: ["chat"],
      }),
      { "/stats": "sidebar" }
    );
  });

  it("survives a hand-edited file of the wrong shape", () => {
    // `getSettings()` coerces on read for exactly this reason: a settings file
    // can legitimately hold junk, and the screen that fixes it has to load.
    for (const parsed of [
      { nav_placement: [] },
      { nav_placement: "toolbox" },
      { nav_placement: null },
      { nav_moved: "/stats" },
      { nav_moved: [null, 7, "/stats"] },
      { toolbox_promoted: {} },
    ]) {
      const out = normalizeNavPlacement(parsed);
      assert.equal(typeof out, "object");
      assert.ok(!Array.isArray(out));
    }
    assert.deepEqual(normalizeNavPlacement({ nav_moved: [null, 7, "/stats"] }), {
      "/stats": "toolbox",
    });
  });
});
