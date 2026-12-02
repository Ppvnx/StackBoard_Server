/**
 * Documents: what the PostToolUse hook records off a tool call, and the three
 * v2 routes that serve the task page's Documents section.
 *
 * The measured thing is WHICH tool call earns a row. Only one that CHANGED a
 * document does — an agent reads a dozen pages to write one, and a list of
 * everything it opened buries the one that matters. A doc-surface tool call is
 * a change unless its own name says it only READS, and a curl is one when it
 * carries a mutating method or a body; a reference the user wants listed anyway
 * is attached by hand.
 *
 * The other measured thing is that a call naming its document only BY ID still
 * earns a row. Most doc tools do: a bare `spreadsheetId` and a prose answer, a
 * `pageId` whose url the response was going to carry before the agent truncated
 * it. An id rebuilds the canonical url, so "changed" and "recorded" do not come
 * apart on how the tool happens to be shaped.
 *
 * A write's own response is read as well as its input, because it answers with
 * the one page it wrote — and for a Confluence REST write that answer, split
 * across `_links.base` + a relative `_links.webui`, is the only place the whole
 * page url exists. The request url is `/wiki/api/v2/pages/…`, an endpoint — but
 * the id in it is the page's, and when the response is truncated or redirected
 * away (which is the normal case: `_links` comes after the page body) that id,
 * as Confluence's own `/wiki/x/…` short link, is all there is left to store.
 *
 * The other half is canonicalisation: `?tab=t.0`, `/edit`, a trailing slash and
 * a `#heading` are four links to one Google Doc, and UNIQUE(task_id, url) only
 * collapses them because the url is reduced before it is stored.
 */
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { BASE_URL, api, startHost, stopHost } from "./helpers/host.mjs";
import { seedFixture } from "./helpers/seed.mjs";

const json = (body) => ({
  method: "POST",
  headers: { "content-type": "application/json" },
  body: JSON.stringify(body),
});

const CONFLUENCE =
  "https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194180/Experiment+Deployment+in+widgets";
const GDOC = "https://docs.google.com/document/d/1OpXbxbQse1vw8MGwdA90WR6tM-QTVgIbifNDDLSQVvQ";
const SHEET_ID = "1bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I";
const SHEET = `https://docs.google.com/spreadsheets/d/${SHEET_ID}`;
const READ_ONLY_SHEET = "3bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I";

let fixture;

const hook = (event, payload) =>
  fetch(`${BASE_URL}/api/agent-hooks/${event}?run=${fixture.runId}`, json(payload));

const urls = async () =>
  (await api(`/api/v2/tasks/${fixture.task.id}/documents`)).items.map((d) => d.url);

before(async () => {
  await startHost();
  fixture = await seedFixture({ title: "Documents fixture" });
});

after(async () => {
  await stopHost();
});

describe("recording from the hooks", () => {
  it("records the Confluence page a write curl answers with", async () => {
    // The request url is an endpoint and the page url is never whole in the
    // body — `_links.base` + a relative `_links.webui` is what the API gives.
    const res = await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: {
        command: `curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages/4015194180 -d @body.json`,
      },
      tool_response: {
        stdout: `{"id":"4015194180","_links":{"webui":"/spaces/BAC/pages/4015194180/Experiment+Deployment+in+widgets","base":"https://acme.atlassian.net/wiki"}}`,
        exit_code: 0,
      },
    });
    assert.equal(res.status, 200);
    assert.deepEqual(await urls(), [CONFLUENCE]);
  });

  it("ignores the page it only read", async () => {
    // A WebFetch, and a GET of the same page's REST endpoint: both reads.
    await hook("PostToolUse", {
      tool_name: "WebFetch",
      tool_input: { url: GDOC, prompt: "what does this say about rollout?" },
      tool_response: { content: "…" },
    });
    await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: { command: "curl -s https://acme.atlassian.net/wiki/api/v2/pages/5557649460" },
      tool_response: {
        stdout: `{"_links":{"webui":"/spaces/BAC/pages/5557649460/Read+Only","base":"https://acme.atlassian.net/wiki"}}`,
        exit_code: 0,
      },
    });
    assert.deepEqual(await urls(), [CONFLUENCE]);
  });

  it("stores one row for the four links that are one Google Doc", async () => {
    for (const link of [
      `${GDOC}/edit?tab=t.0`,
      `${GDOC}/edit#heading=h.abc`,
      `${GDOC}/`,
      GDOC,
    ]) {
      await hook("PostToolUse", {
        tool_name: "mcp__claude_ai_Google_Docs__update",
        tool_input: { url: link, requests: [] },
      });
    }
    const list = await urls();
    assert.deepEqual(list, [CONFLUENCE, GDOC], "every variant collapses onto the canonical url");
  });

  it("ignores a link that is not a document", async () => {
    await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: {
        command: "curl -X POST https://github.com/Acme/widgets/pull/6317/comments -d '{}'",
      },
    });
    assert.deepEqual(await urls(), [CONFLUENCE, GDOC]);
  });

  it("never stores the Confluence REST endpoint an agent curls", async () => {
    // #4055 recorded eight "documents": seven were `/wiki/api/v2/…` endpoints,
    // one still carrying the unexpanded `$ep`. An endpoint is never a row —
    // with no page id in it (a create, or an unexpanded variable) there is
    // nothing to record at all.
    for (const cmd of [
      "curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages -d @new.json",
      'curl -s -X PUT "https://acme.atlassian.net/wiki/api/v2/$ep" -d @body.json',
    ]) {
      await hook("PostToolUse", { tool_name: "Bash", tool_input: { command: cmd } });
    }
    assert.deepEqual(await urls(), [CONFLUENCE, GDOC]);
  });

  it("ignores a document a read's OUTPUT merely mentions", async () => {
    // A grep across the repo surfaces every doc link the code comments carry.
    // None of them is a page this task touched.
    await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: { command: "grep -rn 'http' docs/" },
      tool_response: {
        stdout: `docs/architecture.md:12: see https://acme.atlassian.net/wiki/spaces/ENG/pages/1/Someone+Elses+Page\n`,
        exit_code: 0,
      },
    });
    assert.deepEqual(await urls(), [CONFLUENCE, GDOC]);
  });

  it("reads the url out of a doc-surface MCP write's response", async () => {
    // Atlassian's MCP takes a bare pageId — the url exists nowhere but the
    // answer, and that answer is one page, not a search across the repo.
    await hook("PostToolUse", {
      tool_name: "mcp__claude_ai_Atlassian_MCP__createConfluencePage",
      tool_input: { cloudId: "abc", spaceId: "1", title: "Rollout" },
      tool_response: {
        content: `{"title":"Rollout","_links":{"webui":"https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194181/Rollout"}}`,
      },
    });
    assert.ok(
      (await urls()).includes(
        "https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194181/Rollout"
      )
    );
  });

  it("ignores the page a doc-surface MCP tool only fetched", async () => {
    await hook("PostToolUse", {
      tool_name: "mcp__claude_ai_Atlassian_MCP__getConfluencePage",
      tool_input: { cloudId: "abc", pageId: "4015194182" },
      tool_response: {
        content: `{"_links":{"webui":"https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194182/Read"}}`,
      },
    });
    assert.ok(!(await urls()).some((u) => u.endsWith("/4015194182/Read")));
  });

  it("records the sheet a tool named only by its id", async () => {
    // #4577 rewrote one sheet 49 times and listed nothing: this MCP takes a bare
    // `spreadsheetId` and answers in prose, so no url exists in the call at all.
    // Also the `read` hiding inside `writeSp[read]sheet` — a substring match on
    // the tool name reads this write as a read.
    await hook("PostToolUse", {
      tool_name: "mcp__google-docs__writeSpreadsheet",
      tool_input: {
        spreadsheetId: SHEET_ID,
        range: "Services!F1:J37",
        values: [["Owner Group", "Development Status"]],
      },
      tool_response: {
        content: "Successfully wrote 185 cells (37 rows, 5 columns) to range Services!F1:J37.",
      },
    });
    assert.ok((await urls()).includes(SHEET));
  });

  it("records a change that is not a verb anyone allowlisted", async () => {
    // The other five tools #4577 changed that same sheet with. Formatting, a new
    // tab, a rename and a dropdown are all edits; none says "write".
    for (const tool of [
      "formatCells",
      "addSheet",
      "renameSheet",
      "setColumnWidths",
      "setDropdownValidation",
      "freezeRowsAndColumns",
    ]) {
      await hook("PostToolUse", {
        tool_name: `mcp__google-docs__${tool}`,
        tool_input: { spreadsheetId: SHEET_ID, sheetName: "Services", bold: true },
      });
    }
    // Still ONE row: every variant canonicalises onto the same sheet url.
    assert.equal((await urls()).filter((u) => u === SHEET).length, 1);
  });

  it("records a sheet through the connector, not just the Docs MCP", async () => {
    // Google's three editors are three connectors; naming only Docs left every
    // sheet and every slide deck outside the allowlist.
    await hook("PostToolUse", {
      tool_name: "mcp__claude_ai_Google_Sheets__update_cells",
      tool_input: { spreadsheet_id: "2bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I", values: [] },
      tool_response: { content: "updated" },
    });
    assert.ok(
      (await urls()).includes(
        "https://docs.google.com/spreadsheets/d/2bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I"
      )
    );
  });

  it("still ignores the sheet it only read", async () => {
    // The read half of the same MCP — and `confluence_search`, whose read verb
    // is the LAST word of its name, not the first.
    const before = await urls();
    for (const [tool, input] of [
      ["mcp__google-docs__readSpreadsheet", { spreadsheetId: READ_ONLY_SHEET }],
      ["mcp__google-docs__getSpreadsheetInfo", { spreadsheetId: READ_ONLY_SHEET }],
      ["mcp__google-docs__listTables", { spreadsheetId: READ_ONLY_SHEET }],
      ["mcp__claude_ai_Atlassian_Rovo__confluence_search", { query: READ_ONLY_SHEET }],
    ]) {
      await hook("PostToolUse", { tool_name: tool, tool_input: input });
    }
    assert.deepEqual(await urls(), before);
  });

  it("falls back to the page id when the write's answer is gone", async () => {
    // #4588 edited a TDD four times and listed nothing: `_links` sits after the
    // page body, so `head -c 600` truncated it away and the later writes sent
    // the response to a file (`-o resp.json`) or to `/dev/null`. The id in the
    // request url is the page's, and Confluence's short link is that id in
    // base64url — a link that opens, where the endpoint would not.
    await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: {
        command:
          'curl -s -o /dev/null -w "%{http_code}" -X PUT --data @payload.json ' +
          "https://acme.atlassian.net/wiki/api/v2/pages/5639569409",
      },
      tool_response: { stdout: "200\n", exit_code: 0 },
    });
    // 5639569409 → bytes 01 00 25 50 01 → "AQAlUAE", the `_links.tinyui` the
    // API itself answers with for that page.
    assert.ok((await urls()).includes("https://acme.atlassian.net/wiki/x/AQAlUAE"));
  });

  it("records a draft, whose webui names no page", async () => {
    // A draft answers `"webui":"/pages/resumedraft.action?draftId=…"` — no
    // `/spaces/…` path at all — so `tinyui` is what gets stored.
    await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: { command: "curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages -d @d.json" },
      tool_response: {
        stdout:
          '{"id":"5639569410","_links":{"webui":"/pages/resumedraft.action?draftId=5639569410",' +
          '"tinyui":"/x/AgAlUAE","base":"https://acme.atlassian.net/wiki"}}',
        exit_code: 0,
      },
    });
    assert.ok((await urls()).includes("https://acme.atlassian.net/wiki/x/AgAlUAE"));
  });

  it("records a create whose response went to a file", async () => {
    // #4865: no id in a create's url, no `base` in what it printed — only the
    // relative `webui`, whose `draftId=` is the new page's id.
    await hook("PostToolUse", {
      tool_name: "Bash",
      tool_input: {
        command: "curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages --data @r.json > resp.json",
      },
      tool_response: {
        stdout: "5639569411 draft Retro /pages/resumedraft.action?draftId=5639569411&draftShareId=b7d1\n",
        exit_code: 0,
      },
    });
    assert.ok((await urls()).includes("https://acme.atlassian.net/wiki/x/AwAlUAE"));
  });

  it("stores one row for the page, not two", async () => {
    // The request url and the response both name page 4015194180; the titled
    // `/spaces/…` url wins and the short link is not recorded beside it.
    assert.ok(!(await urls()).some((u) => u === "https://acme.atlassian.net/wiki/x/RABT7w"));
  });
});

describe("the documents routes", () => {
  const NOTES = "https://www.notion.so/Design-Notes-abc123";

  it("attaches a link by hand, doc host or not", async () => {
    // The allowlist governs what gets recorded AUTOMATICALLY. What counts as
    // this task's reading is the user's call, so a hand-attached link is taken
    // as given — here a Figma file no hook would ever record.
    const list = await api(`/api/v2/tasks/${fixture.task.id}/documents`, {
      method: "POST",
      body: JSON.stringify({ url: "https://www.figma.com/design/xyz/Board?node-id=1" }),
    });
    assert.ok(list.items.some((d) => d.url === "https://www.figma.com/design/xyz/Board"));
  });

  it("refuses something that is not a link", async () => {
    const res = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/documents`,
      json({ url: "the design doc" })
    );
    assert.equal(res.status, 400);
  });

  it("removes a document by its canonical url", async () => {
    await api(`/api/v2/tasks/${fixture.task.id}/documents`, {
      method: "POST",
      body: JSON.stringify({ url: `${NOTES}?pvs=4` }),
    });
    assert.ok((await urls()).includes(NOTES));

    const left = await api(
      `/api/v2/tasks/${fixture.task.id}/documents?url=${encodeURIComponent(NOTES)}`,
      { method: "DELETE" }
    );
    assert.ok(!left.items.some((d) => d.url === NOTES));
  });
});

/**
 * The permission half: an agent may write Confluence DRAFTS freely, and may not
 * publish — nor change anything already published — unless the user switched
 * that row to `write`. On every other doc surface the older rule stands: a
 * create runs, an edit of a document the task already has does not.
 *
 * A published page is readable by its whole space the moment it exists — a
 * teammate reads it without ever being asked — so it is the one outbound act
 * with no queue to park it in: the page IS the artifact, and the only review
 * that means anything happens before it lands. A draft is not that, which is
 * why writing one is free and Google's editors, which have no draft state, get
 * no such latitude. The gate runs at PreToolUse on EVERY tool, not just Bash,
 * because the call that edits a page is a `curl -X PUT` as often as it is a
 * doc-surface MCP tool, and it reuses the recording side's own classifier so a
 * call cannot be a write here and a read there.
 */
describe("document permissions", () => {
  const PAGE =
    "https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/Retention+Decision";
  let docId;

  const pre = (payload) =>
    fetch(`${BASE_URL}/api/agent-hooks/PreToolUse?run=${fixture.runId}`, json(payload));

  before(async () => {
    const list = await api(`/api/v2/tasks/${fixture.task.id}/documents`, {
      method: "POST",
      body: JSON.stringify({ url: PAGE }),
    });
    docId = list.items.find((d) => d.url === PAGE).id;
  });

  it("files every row as read — a document the agent made included", async () => {
    const { items } = await api(`/api/v2/tasks/${fixture.task.id}/documents`);
    assert.ok(items.length > 0);
    for (const d of items) assert.equal(d.permission, "read", d.url);
    assert.ok(items.every((d) => d.copy_of === null));
  });

  it("denies a curl that would change a document this task has", async () => {
    const res = await pre({
      tool_name: "Bash",
      tool_input: {
        command: `curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 -d @body.json`,
      },
    });
    const body = await res.json();
    assert.equal(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(body));
    assert.match(body.hookSpecificOutput.permissionDecisionReason, /Retention Decision|7001/);
    assert.match(body.hookSpecificOutput.permissionDecisionReason, /write/);
  });

  it("denies the same change made through a doc-surface MCP tool", async () => {
    // No url anywhere in the call — the page id in the request path is what
    // names it, exactly as the recording side reads it.
    const res = await pre({
      tool_name: "mcp__atlassian__updateConfluencePage",
      tool_input: { pageId: "7001", body: "new text" },
    });
    const body = await res.json();
    assert.equal(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(body));
  });

  it("lets a READ of that same document through", async () => {
    for (const payload of [
      { tool_name: "Bash", tool_input: { command: `curl -s https://acme.atlassian.net/wiki/api/v2/pages/7001` } },
      { tool_name: "mcp__atlassian__getConfluencePage", tool_input: { pageId: "7001" } },
    ]) {
      const body = await (await pre(payload)).json();
      assert.notEqual(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(payload));
    }
  });

  it("denies a CREATE that would PUBLISH the page", async () => {
    // The whole point: a created page is readable by its space the moment it
    // exists, so it is an outbound act with no queue to park it in. `status` is
    // optional on the v2 create and defaults to `current` — absent is published.
    for (const payload of [
      {
        tool_name: "mcp__atlassian__createConfluencePage",
        tool_input: { spaceKey: "BAC", title: "Findings", body: "…" },
      },
      {
        tool_name: "Bash",
        tool_input: {
          command:
            `curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages ` +
            `-d '{"spaceId":"123","title":"Findings","body":{"storage":{"value":"<p>…</p>"}}}'`,
        },
      },
    ]) {
      const body = await (await pre(payload)).json();
      assert.equal(
        body.hookSpecificOutput?.permissionDecision,
        "deny",
        JSON.stringify(payload)
      );
      assert.match(body.hookSpecificOutput.permissionDecisionReason, /draft/i);
    }
  });

  it("lets a DRAFT create through, however the status is spelled", async () => {
    for (const payload of [
      {
        tool_name: "mcp__atlassian__createConfluencePage",
        tool_input: { spaceKey: "BAC", title: "Findings", body: "…", status: "draft" },
      },
      {
        tool_name: "Bash",
        tool_input: {
          command:
            `curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages ` +
            `-d '{"spaceId":"123","status":"draft","title":"Findings"}'`,
        },
      },
    ]) {
      const body = await (await pre(payload)).json();
      assert.notEqual(
        body.hookSpecificOutput?.permissionDecision,
        "deny",
        JSON.stringify(payload)
      );
    }
  });

  it("reads the status out of the --data @file body", async () => {
    // How a page body is actually sent: escaping storage-format HTML onto a
    // command line is not a thing that happens, so a gate that only reads the
    // visible command denies every real create. The hook runs on this host in
    // the session's own cwd — #4588 wrote exactly this file.
    const dir = mkdtempSync(join(tmpdir(), "sb-doc-"));
    const url = "https://acme.atlassian.net/wiki/api/v2/pages";
    const decision = async () =>
      (
        await (
          await pre({
            cwd: dir,
            tool_name: "Bash",
            tool_input: { command: `curl -s -X POST ${url} --data @payload.json` },
          })
        ).json()
      ).hookSpecificOutput?.permissionDecision;

    writeFileSync(join(dir, "payload.json"), JSON.stringify({ title: "T", status: "current" }));
    assert.equal(await decision(), "deny", "a published body in a file is still published");

    writeFileSync(join(dir, "payload.json"), JSON.stringify({ title: "T", status: "draft" }));
    assert.notEqual(await decision(), "deny", "and a draft one is a draft");
  });

  it("denies publishing onto a page the task has never seen", async () => {
    // The other half of the same rule: `blocked` only covers pages the task
    // HAS, so an edit of someone else's published page used to run on its first
    // touch and only be refused once PostToolUse had filed the row.
    const body = await (
      await pre({
        tool_name: "Bash",
        tool_input: {
          command: `curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/9999 -d @b.json`,
        },
      })
    ).json();
    assert.equal(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(body));
  });

  it("lets the agent go on editing its own DRAFT", async () => {
    // A draft that may be written once is a draft for nothing: the create and
    // the edits after it are one flow, and nobody but its author can read any
    // of it. 7001 is this task's document, at `read`.
    const body = await (
      await pre({
        tool_name: "Bash",
        tool_input: {
          command:
            `curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 ` +
            `-d '{"status":"draft","title":"Retention Decision","version":{"number":2}}'`,
        },
      })
    ).json();
    assert.notEqual(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(body));
  });

  it("lets a Google create through — those hosts have no draft state", async () => {
    const body = await (
      await pre({
        tool_name: "mcp__google-docs__createDocument",
        tool_input: { title: "Findings" },
      })
    ).json();
    assert.notEqual(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(body));
  });

  it("lets a draft CREATE through when it prints the space's page prefix", async () => {
    // The create's own output line — `print('…/spaces/BAC/pages/' + id)` —
    // reduces to the space's page LIST once the trailing slash is dropped.
    // Recorded as a row (#4507) that prefix made every later create look like
    // an edit of a document the task already had, so no page could be made.
    const cmd =
      `curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages ` +
      `-d '{"status":"draft","title":"Findings"}' ` +
      `| python3 -c "print('https://acme.atlassian.net/wiki/spaces/BAC/pages/'+d['id'])"`;
    const body = await (await pre({ tool_name: "Bash", tool_input: { command: cmd } })).json();
    assert.notEqual(body.hookSpecificOutput?.permissionDecision, "deny", JSON.stringify(body));

    await hook("PostToolUse", { tool_name: "Bash", tool_input: { command: cmd } });
    assert.ok(
      !(await urls()).includes("https://acme.atlassian.net/wiki/spaces/BAC/pages"),
      "a page list is not a document"
    );
  });

  it("PATCH grants write, and the same call takes it back", async () => {
    const granted = await api(
      `/api/v2/tasks/${fixture.task.id}/documents/${docId}`,
      { method: "PATCH", body: JSON.stringify({ permission: "write" }) }
    );
    assert.equal(granted.items.find((d) => d.id === docId).permission, "write");

    const body = await (
      await pre({
        tool_name: "Bash",
        tool_input: { command: `curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 -d @b.json` },
      })
    ).json();
    assert.notEqual(body.hookSpecificOutput?.permissionDecision, "deny", "write means write");

    const revoked = await api(
      `/api/v2/tasks/${fixture.task.id}/documents/${docId}`,
      { method: "PATCH", body: JSON.stringify({ permission: "read" }) }
    );
    assert.equal(revoked.items.find((d) => d.id === docId).permission, "read");
  });

  it("a grant on one row frees the PAGE, not just that spelling", async () => {
    // One page, two stored urls: the titled path and Confluence's own short
    // link, which is what gets stored whenever the write's answer was truncated
    // away. #4507 granted write on one row and stayed blocked, because the
    // sibling row still read `read` and the gate matched rows, not pages.
    const TINY = "https://acme.atlassian.net/wiki/x/WRs"; // 7001, little-endian
    const list = await api(`/api/v2/tasks/${fixture.task.id}/documents`, {
      method: "POST",
      body: JSON.stringify({ url: TINY }),
    });
    const tinyId = list.items.find((d) => d.url === TINY).id;

    const write = (id, permission) =>
      api(`/api/v2/tasks/${fixture.task.id}/documents/${id}`, {
        method: "PATCH",
        body: JSON.stringify({ permission }),
      });
    const denied = async () =>
      (
        await (
          await pre({
            tool_name: "mcp__atlassian__updateConfluencePage",
            tool_input: { pageId: "7001", body: "new text" },
          })
        ).json()
      ).hookSpecificOutput?.permissionDecision === "deny";

    assert.ok(await denied(), "both rows read");
    await write(docId, "write");
    assert.ok(!(await denied()), "a grant on the titled row frees the short link too");
    await write(docId, "read");
    await write(tinyId, "write");
    assert.ok(!(await denied()), "and the grant on the short link frees the titled row");

    await write(tinyId, "read");
    await api(
      `/api/v2/tasks/${fixture.task.id}/documents?url=${encodeURIComponent(TINY)}`,
      { method: "DELETE" }
    );
  });

  it("404s a PATCH of a document this task does not have", async () => {
    const res = await fetch(`${BASE_URL}/api/v2/tasks/${fixture.task.id}/documents/999999`, {
      method: "PATCH",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ permission: "write" }),
    });
    assert.equal(res.status, 404);
  });

  it("refuses to copy a document on a host it holds no credentials for", async () => {
    // Notion: nothing here can read the page, so the honest answer is a
    // refusal. Inventing one would attach a row pointing at the original.
    const list = await api(`/api/v2/tasks/${fixture.task.id}/documents`, {
      method: "POST",
      body: JSON.stringify({ url: "https://www.notion.so/Spec-999" }),
    });
    const id = list.items.find((d) => d.url === "https://www.notion.so/Spec-999").id;
    const res = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/documents/${id}/copy`,
      { method: "POST" }
    );
    assert.equal(res.status, 409);
    const body = await res.json();
    assert.match(body.error.message, /Confluence page or a Google/);
  });

  it("reports the Confluence copy it could not make rather than claiming one", async () => {
    // The harness host has no Jira credentials, so the copy fails — and says
    // so. A copy that silently did nothing would leave the user granting write
    // on the original, which is the whole thing this button avoids.
    const res = await fetch(
      `${BASE_URL}/api/v2/tasks/${fixture.task.id}/documents/${docId}/copy`,
      { method: "POST" }
    );
    assert.equal(res.status, 409);
    assert.match((await res.json()).error.message, /Confluence refused|credentials/);
  });
});
