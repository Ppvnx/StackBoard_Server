/**
 * CODEOWNERS matching — the strongest reviewer suggestion there is, because
 * it is the one that is written down rather than inferred.
 *
 * Pure, so this needs no repo and no host. What matters most here is that a
 * pattern never matches MORE than it should: every row this produces is shown
 * to the user as "owns 3 of your 5 files", and a too-wide glob puts the wrong
 * team in front of them wearing that sentence.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  codeownerMatches,
  codeownerTally,
  codeownersFor,
  parseCodeowners,
} from "../lib/codeowners.mjs";

describe("parseCodeowners", () => {
  it("keeps the rules and drops everything that is not one", () => {
    const rules = parseCodeowners(
      [
        "# the platform team owns everything by default",
        "*       @acme/platform",
        "",
        "/docs/  @writer   # trailing comment",
        "no-owner-here",
        "   ",
        "lib/pay/** @acme/payments @security-lead",
      ].join("\n")
    );
    assert.deepEqual(rules, [
      { pattern: "*", owners: ["@acme/platform"] },
      { pattern: "/docs/", owners: ["@writer"] },
      { pattern: "lib/pay/**", owners: ["@acme/payments", "@security-lead"] },
    ]);
  });
});

describe("codeownerMatches", () => {
  const cases = [
    // [pattern, path, expected]
    ["*", "lib/db.ts", true],
    ["**", "lib/db.ts", true],
    // A bare name matches at any depth, gitignore's rule.
    ["README.md", "README.md", true],
    ["README.md", "docs/deep/README.md", true],
    ["README.md", "docs/README.mdx", false],
    ["docs", "docs/a/b.md", true],
    // Anchored at the root by a leading slash.
    ["/docs/", "docs/a.md", true],
    ["/docs/", "lib/docs/a.md", false],
    // A directory pattern owns everything under it, and nothing beside it.
    ["lib/", "lib/db.ts", true],
    ["lib/", "libs/db.ts", false],
    ["lib/", "lib", false],
    // `*` does not cross a separator; `**` does.
    ["lib/*.ts", "lib/db.ts", true],
    ["lib/*.ts", "lib/api/db.ts", false],
    ["lib/**/*.ts", "lib/api/v2/db.ts", true],
    ["lib/**", "lib/api/db.ts", true],
    // `a/**/b` still matches `a/b` — the segment can span nothing.
    ["lib/**/db.ts", "lib/db.ts", true],
    // A file pattern naming a directory owns what is under it.
    ["app/api", "app/api/route.ts", true],
    // Dots are literal, not "any character".
    ["lib/db.ts", "lib/dbXts", false],
  ];
  for (const [pattern, path, expected] of cases) {
    it(`${expected ? "owns" : "does not own"}: ${pattern} vs ${path}`, () => {
      assert.equal(codeownerMatches(pattern, path), expected);
    });
  }
});

describe("codeownersFor", () => {
  const rules = parseCodeowners(
    ["* @acme/platform", "lib/ @acme/core", "lib/pay/** @acme/payments"].join("\n")
  );

  it("takes the LAST matching rule, which is GitHub's rule", () => {
    assert.deepEqual(codeownersFor(rules, "README.md"), ["@acme/platform"]);
    assert.deepEqual(codeownersFor(rules, "lib/db.ts"), ["@acme/core"]);
    assert.deepEqual(
      codeownersFor(rules, "lib/pay/charge.ts"),
      ["@acme/payments"],
      "the specific line below overrides the general one above"
    );
  });

  it("answers nothing for a path nobody claims", () => {
    assert.deepEqual(codeownersFor(parseCodeowners("lib/ @core"), "app/page.tsx"), []);
  });
});

describe("codeownerTally", () => {
  const rules = parseCodeowners(
    ["* @acme/platform", "lib/pay/** @payments-lead", "ops/ hello@acme.com"].join("\n")
  );

  it("counts the files each owner covers, strongest first", () => {
    const tally = codeownerTally(rules, [
      "lib/pay/charge.ts",
      "lib/pay/refund.ts",
      "README.md",
    ]);
    assert.deepEqual(tally, [
      { login: "payments-lead", kind: "user", files: 2 },
      { login: "acme/platform", kind: "team", files: 1 },
    ]);
  });

  it("drops an email owner — it is neither a login nor a team", () => {
    assert.deepEqual(codeownerTally(rules, ["ops/deploy.sh"]), []);
  });
});
