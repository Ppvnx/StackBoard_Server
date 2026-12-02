// Regenerates internal/tasks' golden outputs (testdata/golden.json) from the TypeScript host.
//
//   STACKBOARD_TS=/path/to/StackBoard node internal/tasks/testdata/gen/gen.mjs
//
// Read-only against the TS checkout: modules load through its own jiti with the fs cache OFF, and
// the DB and settings are temp files. Node must be an even-major LTS (the TS host's rule).
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const TS = process.env.STACKBOARD_TS;
if (!TS) throw new Error("set STACKBOARD_TS to the TypeScript host checkout");
const here = dirname(fileURLToPath(import.meta.url));
const tmp = mkdtempSync(join(tmpdir(), "sb-tasks-gen-"));
process.env.STACKBOARD_SETTINGS = join(tmp, "settings.json");
process.env.STACKBOARD_DB = join(tmp, "db.sqlite");
process.env.STACKBOARD_WORKTREES = join(tmp, "worktrees");
process.env.STACKBOARD_EXTENSIONS = join(tmp, "extensions");
const stub = join(tmp, "extensions-stub.mjs");
writeFileSync(stub, "export const ownedEnabled = () => true;\nexport const apiWithdrawn = () => false;\nexport const extensionHost = {};\n");
const { createJiti } = await import(join(TS, "node_modules/jiti/lib/jiti.mjs"));
const jiti = createJiti(join(TS, "lib/"), {
  fsCache: false,
  moduleCache: true,
  interopDefault: true,
  alias: { "@/": join(TS, "/") },
});
const load = (m) => jiti.import(join(TS, m));
const tasks = await load("lib/tasks.ts");
const { getDb } = await load("lib/db.ts");
const { confluenceContentId } = await load("lib/confluence_url.mjs");
const { slugify } = await load("lib/git.ts");
const settingsMod = await load("lib/settings.ts");

const SHEET_ID = "1bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I";
const GDOC = "https://docs.google.com/document/d/1OpXbxbQse1vw8MGwdA90WR6tM-QTVgIbifNDDLSQVvQ";
const urls = [
  "https://acme.atlassian.net/wiki/spaces/BAC/pages/4015194180/Experiment+Deployment+in+widgets",
  `${GDOC}/edit?tab=t.0`, `${GDOC}/edit#heading=h.abc`, `${GDOC}/`, GDOC,
  "http://www.notion.so/Spec-999?pvs=4", "https://www.figma.com/design/xyz/Board?node-id=1",
  "the design doc", "  https://example.com/a/b///  ", "ftp://x/y", "https://a b", "",
  "https://acme.atlassian.net/wiki/x/AQAlUAE", "https://acme.atlassian.net/wiki/spaces/BAC/pages",
  "https://acme.atlassian.net/wiki/spaces/BAC/pages/edit-v2/7001", "https://acme.atlassian.net/wiki/x/A",
  "https://acme.atlassian.net/wiki/x/AAAA", "https://docs.google.com/spreadsheets/d/abc/edit#gid=0",
];
const texts = [
  `{"id":"4015194180","_links":{"webui":"/spaces/BAC/pages/4015194180/Experiment","base":"https://acme.atlassian.net/wiki"}}`,
  `see https://acme.atlassian.net/wiki/spaces/ENG/pages/1/Someone+Elses+Page and ${GDOC}/edit?x=1 and https://acme.atlassian.net/wiki/spaces/BAC/pages\n`,
  `print('https://acme.atlassian.net/wiki/spaces/BAC/pages/' + d['id'])`,
  `{"spreadsheetId":"${SHEET_ID}","range":"A1"}`, `{"spreadsheet_id":"2bXaHyJOtSX2PF7FbLW46BVdObU5Zgzb7xCChHzrxA0I"}`,
  `curl https://sheets.googleapis.com/v4/spreadsheets/${SHEET_ID}/values/A1 and documents/d/1OpXbxbQse1vw8MGwdA90WR6tM`,
  `"presentationId": "3OpXbxbQse1vw8MGwdA90WR6tM-QTVgIbifNDDLSQ" https://notion.so/x https://team.notion.so/y)`,
  "nothing here", `https://docs.google.com/presentation/d/zzzzzzzzzzzzzzzzzzzzzzzzz/edit tail`,
];
const writes = [
  ["Bash", { command: "curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages/4015194180 -d @body.json" }],
  ["Bash", { command: "curl -s https://acme.atlassian.net/wiki/api/v2/pages/5557649460" }],
  ["Bash", { command: "curl -X POST https://github.com/Acme/widgets/pull/6317/comments -d '{}'" }],
  ["Bash", { command: "curl --request=PATCH x" }], ["Bash", { command: "curl --data-urlencode a=b x" }],
  ["Bash", { command: "grep -rn 'http' docs/" }], ["Bash", { command: 42 }], ["Bash", null],
  ["WebFetch", { url: GDOC }], ["Write", { file_path: "a.md", content: GDOC }],
  ["mcp__claude_ai_Google_Docs__update", { url: GDOC }],
  ["mcp__claude_ai_Atlassian_MCP__createConfluencePage", { title: "x" }],
  ["mcp__claude_ai_Atlassian_MCP__getConfluencePage", { pageId: "1" }],
  ["mcp__google-docs__writeSpreadsheet", { spreadsheetId: SHEET_ID }],
  ["mcp__google-docs__readSpreadsheet", {}], ["mcp__google-docs__getSpreadsheetInfo", {}],
  ["mcp__google-docs__listTables", {}], ["mcp__claude_ai_Atlassian_Rovo__confluence_search", {}],
  ["mcp__google-docs__formatCells", {}], ["mcp__google-docs__setDropdownValidation", {}],
  ["mcp__claude_ai_Google_Sheets__update_cells", {}], ["mcp__notion__notion-fetch", {}],
  ["mcp__notion__notion-create-pages", {}], ["mcp__google-docs__getHTML", {}], ["mcp__x__GoogleSlidesExportPdf", {}],
];
const confluence = [
  [`curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages/4015194180 -d @body.json`,
    `{"id":"4015194180","_links":{"webui":"/spaces/BAC/pages/4015194180/Experiment+Deployment+in+widgets","base":"https://acme.atlassian.net/wiki"}}`],
  [`curl -s -o /dev/null -w "%{http_code}" -X PUT --data @payload.json https://acme.atlassian.net/wiki/api/v2/pages/5639569409`, "200\n"],
  ["curl -s -X PUT https://acme.atlassian.net/wiki/api/v2/pages -d @d.json",
    '{"id":"5639569410","_links":{"webui":"/pages/resumedraft.action?draftId=5639569410","tinyui":"/x/AgAlUAE","base":"https://acme.atlassian.net/wiki"}}'],
  ["curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages --data @r.json > resp.json",
    "5639569411 draft Retro /pages/resumedraft.action?draftId=5639569411&draftShareId=b7d1\n"],
  ["curl -s -X POST https://acme.atlassian.net/wiki/api/v2/pages -d @new.json", ""],
  ['curl -s -X PUT "https://acme.atlassian.net/wiki/api/v2/$ep" -d @body.json', ""],
  ["curl https://acme.atlassian.net/wiki/rest/api/content/255", ""], ["", ""],
];
const prs = [
  "https://github.com/Acme/StackBoard/pull/424242/files#diff-abc", "http://GITHUB.com/a/b/pull/7/", " https://github.com/a/b/pull/7223/ ",
  "https://github.com/a/b/issues/7", "https://example.com/not/a/pr", "github.com/a/b/pull/1",
];

const out = { canonicalDocUrl: [], docUrlsIn: [], confluenceContentId: [], googleDocUrls: [], isDocWrite: [],
  confluenceWriteUrl: [], canonicalPrUrl: [], slugify: [], deny: null, signature: null };
for (const u of urls) {
  out.canonicalDocUrl.push([u, tasks.canonicalDocUrl(u) ?? ""]);
  out.confluenceContentId.push([u, confluenceContentId(u) ?? ""]);
}
for (const t of [...texts, ...urls]) {
  out.docUrlsIn.push([t, tasks.docUrlsIn(t)]);
  out.googleDocUrls.push([t, tasks.googleDocUrls(t)]);
}
for (const [name, input] of writes) out.isDocWrite.push([name, input, tasks.isDocWrite(name, input)]);
for (const [c, a] of confluence) out.confluenceWriteUrl.push([c, a, tasks.confluenceWriteUrl(c, a) ?? ""]);
for (const p of prs) out.canonicalPrUrl.push([p, tasks.canonicalPrUrl(p) ?? ""]);
for (const s of ["SB-12", " Abc-496 Integration test for Widgets! ", "--a__b--", "Ünïcode Ä 9", ""]) out.slugify.push([s, slugify(s)]);

// ── docWriteDenyReason over a seeded task ──
const db = getDb();
const taskId = Number(db.prepare(`INSERT INTO task (title, jira_key) VALUES ('gate', 'SB-1')`).run().lastInsertRowid);
const docs = [
  ["https://acme.atlassian.net/wiki/spaces/BAC/pages/7001/Retention+Decision", "read", "Retention Decision"],
  ["https://acme.atlassian.net/wiki/x/WRsAAA", "read", null], // 7001's short link: the same page
  ["https://acme.atlassian.net/wiki/spaces/BAC/pages/8001/Granted", "write", null],
  [`https://docs.google.com/spreadsheets/d/${SHEET_ID}`, "read", null],
  ["https://www.notion.so/Spec-999", "read", null],
];
for (const [url, perm, title] of docs) {
  db.prepare(`INSERT INTO task_document (task_id, url, permission, title) VALUES (?, ?, ?, ?)`).run(taskId, url, perm, title);
}
const cwd = join(tmp, "cwd");
mkdirSync(cwd);
const files = { "draft.json": `{"status":"draft","title":"x"}`, "pub.json": `{"status":"current"}` };
for (const [f, c] of Object.entries(files)) writeFileSync(join(cwd, f), c);
const denyCases = [
  ["Bash", { command: "curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/7001 -d @body.json" }],
  ["mcp__atlassian__updateConfluencePage", { pageId: "7001", body: "new text" }],
  ["Bash", { command: "curl -s https://acme.atlassian.net/wiki/api/v2/pages/7001" }],
  ["mcp__atlassian__getConfluencePage", { pageId: "7001" }],
  ["Bash", { command: "curl -X POST https://acme.atlassian.net/wiki/api/v2/pages -d @pub.json" }],
  ["Bash", { command: "curl -X POST https://acme.atlassian.net/wiki/api/v2/pages --data @draft.json" }],
  ["Bash", { command: `curl -X POST https://acme.atlassian.net/wiki/api/v2/pages -d '{\"status\":\"draft\"}'` }],
  ["mcp__atlassian__createConfluencePage", { spaceId: "1", title: "New", status: "draft" }],
  ["mcp__atlassian__createConfluencePage", { spaceId: "1", title: "New" }],
  ["Bash", { command: "curl -X PUT https://acme.atlassian.net/wiki/api/v2/pages/8001 -d @pub.json" }],
  ["mcp__google-docs__writeSpreadsheet", { spreadsheetId: SHEET_ID, range: "A1" }],
  ["mcp__google-docs__createSpreadsheet", { title: "fresh" }],
  ["mcp__notion__notion-update-page", { url: "https://www.notion.so/Spec-999" }],
  ["mcp__atlassian__editJiraIssue", { issueIdOrKey: "ABC-1" }],
  ["Bash", { command: "curl -X PUT https://acme.atlassian.net/wiki/x/WRsAAA -d @pub.json" }],
  ["mcp__atlassian__updateConfluencePage", { content_id: 7001, title: "<b>&</b> " }],
];
out.deny = { docs, files, cases: denyCases.map(([n, i]) => [n, i, tasks.docWriteDenyReason(taskId, n, i, cwd) ?? ""]) };

// ── mcpSignatureFor over settings variants ──
const repoId = Number(db.prepare(`INSERT INTO repo (name, path) VALUES ('r', '/tmp/r')`).run().lastInsertRowid);
db.prepare(`INSERT INTO workspace (task_id, repo_id, is_primary) VALUES (?, ?, 1)`).run(taskId, repoId);
const variants = [
  {},
  { mcp: { strict: false, stackboard: true, servers: [
    { id: "zeta", label: "Z", enabled: true, transport: "stdio", command: "z" },
    { id: "alpha", label: "A", enabled: false, transport: "http", url: "http://x", repo_defaults: { [repoId]: true } },
    { id: "mid", label: "M", enabled: true, transport: "stdio", command: "m", repo_defaults: { [repoId]: false } } ] },
    skills: { entries: [{ id: "s2", kind: "dir", source: "/s2", enabled: true }, { id: "s1", kind: "url", source: "u", enabled: false }] },
    plugins: { entries: [{ id: "p1", kind: "dir", source: "/p", enabled: true }] },
    tools: { defaults: { slack_post: { enabled: false }, gen_image: { enabled: true, repo_defaults: { [repoId]: false } } } } },
];
const overrides = [
  [null, null],
  [JSON.stringify({ alpha: false, zeta: false, nope: true }), JSON.stringify({ skills: { s1: true }, tools: { slack_post: true, extra_tool: false } })],
];
out.signature = { repoId, cases: [] };
for (const v of variants) {
  writeFileSync(process.env.STACKBOARD_SETTINGS, JSON.stringify(v));
  await new Promise((r) => setTimeout(r, 20)); // getSettings trusts its cache for the rest of a turn
  const s = settingsMod.getSettings();
  for (const [mcp, extra] of overrides) {
    out.signature.cases.push([v, mcp, extra, tasks.mcpSignatureFor({ id: taskId, mcp_overrides: mcp, extra_overrides: extra }, s)]);
  }
}

writeFileSync(join(here, "..", "golden.json"), JSON.stringify(out, null, 1) + "\n");
rmSync(tmp, { recursive: true, force: true });
console.log("wrote testdata/golden.json");
