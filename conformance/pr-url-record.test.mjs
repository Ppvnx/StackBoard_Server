/**
 * Which Bash command earns a `task_pr` row.
 *
 * The PostToolUse hook is the only writer of task_pr, and it gates on the
 * command rather than on the output: read-only commands (`gh pr list`, a GET
 * of the pulls endpoint) print PR urls from all over the place, and attaching
 * those mis-attributes them to whatever task the session happens to be.
 *
 * The gate used to name `gh pr` subcommands only. An agent whose `gh` cannot
 * resolve github.com falls back to curl against the REST API — that is how
 * ABC-1445 opened widgets#6985 with nothing tracking it. A write to
 * `repos/<o>/<r>/pulls` counts now; a read of it still does not.
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

const PR = "https://github.com/Acme/widgets/pull/6985";
const OTHER = "https://github.com/Acme/widgets/pull/1234";

let fixture;

const hook = (command, stdout) =>
  fetch(`${BASE_URL}/api/agent-hooks/PostToolUse?run=${fixture.runId}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({
      tool_name: "Bash",
      tool_input: { command },
      tool_response: { stdout, exit_code: 0 },
    }),
  });

// `…/prs` only writes; the task's CI read is where its PR rows surface.
const urls = async () =>
  (await api(`/api/v2/tasks/${fixture.task.id}/ci`)).prs.map((p) => p.url);

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "PR url fixture" });
});

after(async () => {
  await stopHost();
});

describe("PR urls off the PostToolUse hook", () => {
  it("records the PR a curl POST to the pulls endpoint created", async () => {
    // The shape ABC-1445 actually ran: `gh` was unusable, so the agent POSTed
    // the payload itself and printed the response's html_url.
    const res = await hook(
      `curl -s --resolve api.github.com:443:140.82.114.5 -H "Authorization: Bearer $(gh auth token)" ` +
        `-X POST https://api.github.com/repos/Acme/widgets/pulls -d @pr.json`,
      PR
    );
    assert.equal(res.status, 200);
    assert.deepEqual(await urls(), [PR]);
  });

  it("ignores a read of the same endpoint", async () => {
    // `GET …/pulls` lists every open PR in the repo — the mis-attribution the
    // command gate exists for.
    await hook(
      `curl -s https://api.github.com/repos/Acme/widgets/pulls`,
      `[{"html_url":"${OTHER}"}]`
    );
    assert.deepEqual(await urls(), [PR], "the listed PR is not this task's");
  });

  it("still records a plain gh pr create", async () => {
    await hook(`gh pr create --fill --base master`, `${OTHER}\n`);
    assert.deepEqual((await urls()).sort(), [OTHER, PR].sort());
  });
});
