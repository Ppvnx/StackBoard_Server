/**
 * An agent that has to touch Jira or Confluence curls the REST API, and the
 * credential for both is the ONE Atlassian token in Settings → Jira. It used
 * to reach the session only as whatever the user's shell exported, which is
 * nothing at all when the host was launched from the .app — so
 * stackboardLauncherEnv exports it.
 *
 * lib/pty.ts can't be imported outside Next (node-pty + the DB), so this is
 * pinned as source, like test/todo-tools-env.test.mjs.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const pty = fs.readFileSync(path.join(ROOT, "lib/pty.ts"), "utf8");
const body = (() => {
  const from = pty.slice(pty.indexOf("export function stackboardLauncherEnv"));
  return from.slice(0, from.indexOf("\n}"));
})();

describe("spawned sessions carry the Atlassian credential", () => {
  it("exports all three parts a Basic auth curl needs", () => {
    for (const v of ["JIRA_API_TOKEN", "JIRA_EMAIL", "JIRA_HOST"])
      assert.match(body, new RegExp(`env\\.${v} = `), `${v} is not exported`);
  });

  it("strips the host's trailing slash so a path composes", () => {
    assert.match(body, /env\.JIRA_HOST = jira\.host\.replace\(/);
  });

  it("exports nothing when the credential is incomplete", () => {
    assert.match(body, /if \(jira\.host && jira\.email && jira\.api_token\)/);
  });
});
