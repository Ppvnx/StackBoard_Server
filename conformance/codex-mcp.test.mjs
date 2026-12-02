/**
 * A Codex session's MCP servers ride its argv (`-c mcp_servers.<id>={…}`), not
 * the shared `-p stackboard` profile, and a server the user's own config.toml
 * defines is left to it. Both rules were measured against codex-cli 0.153.4:
 *   - the profile is read at boot by every Codex session, so sessions launched
 *     together read the LAST one written — one run id, one task's toggles;
 *   - two `[mcp_servers.memecho]` tables (the memecho-sync stdio bridge in
 *     config.toml, StackBoard's HTTP one) merge into one Codex refuses —
 *     "url is not supported for stdio" — and the session dies at boot.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { codexMcpOverrides, mcpServerInline, tomlMcpServerIds, tomlStr } from "../lib/codex_mcp.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

const sb = {
  id: "stackboard",
  transport: "stdio",
  command: "node",
  args: ["/repo/mcp-servers/agent-state/server.mjs"],
  env: { STACKBOARD_RUN_ID: "42", HOOK_BASE_URL: "http://localhost:8442" },
};
const memecho = {
  id: "memecho",
  transport: "http",
  url: "https://memecho.example/api/mcp",
  headers: { "X-Team": 'a "b"' },
  oauth: { clientId: "0oax", callbackPort: 3100 },
};
const BASE = `model = "gpt"
[mcp_servers.memecho]
command = "/x/memecho-sync.sh"
args = ["--mcp", "codex"]

[mcp_servers.memecho.env]
A = "1"

[mcp_servers."has.dot"]
command = "y"
  [ mcp_servers.indented ]  # comment
command = "z"
`;

describe("codex MCP argv", () => {
  it("renders each transport in the fields Codex reads", () => {
    assert.equal(
      mcpServerInline(sb),
      '{ command = "node", args = ["/repo/mcp-servers/agent-state/server.mjs"], env = { STACKBOARD_RUN_ID = "42", HOOK_BASE_URL = "http://localhost:8442" } }'
    );
    // Headers and the pre-registered OAuth client are carried, not dropped.
    assert.equal(
      mcpServerInline(memecho),
      '{ url = "https://memecho.example/api/mcp", http_headers = { X-Team = "a \\"b\\"" }, oauth = { client_id = "0oax", callback_port = 3100 } }'
    );
    assert.equal(mcpServerInline({ id: "x", transport: "http", url: "u" }), '{ url = "u" }');
    assert.equal(tomlStr('a\\b\n"c"\t'), '"a\\\\b\\n\\"c\\"\\t"');
  });

  it("reads the server tables a config.toml defines, sub-tables excluded", () => {
    assert.deepEqual(tomlMcpServerIds(BASE), ["memecho", "has.dot", "indented"]);
  });

  it("leaves a server the user's config already defines to it", () => {
    const args = codexMcpOverrides([sb, memecho], { baseConfig: BASE });
    assert.deepEqual(args.filter((_, i) => i % 2 === 0), ["-c"]);
    assert.match(args[1], /^mcp_servers\.stackboard=\{ command = "node"/);
    assert.ok(!args.some((a) => a.includes("memecho")));
  });

  it("strict switches off the user's other servers — the ones `-c` can address", () => {
    const args = codexMcpOverrides([sb], { baseConfig: BASE, strict: true });
    assert.deepEqual(args.slice(2), [
      "-c", "mcp_servers.memecho.enabled=false",
      "-c", "mcp_servers.indented.enabled=false",
    ]);
    // `-c` splits its key path on every dot, so a dotted id can't be named.
    assert.ok(!args.some((a) => a.includes("has.dot")));
    assert.deepEqual(codexMcpOverrides([sb, memecho], { baseConfig: BASE, strict: true }).slice(2), [
      "-c", "mcp_servers.indented.enabled=false",
    ]);
  });

  it("lib/codex.ts hands the overrides and the system prompt back as argv", () => {
    const codex = fs.readFileSync(path.join(ROOT, "lib/codex.ts"), "utf8");
    assert.match(codex, /codexMcpOverrides\(pinned, \{ baseConfig, strict: settings\.mcp\.strict \}\)/);
    assert.match(codex, /`developer_instructions=\$\{tomlStr\(session\.systemPrompt\)\}`/);
    // Nothing per session may be written into the shared profile.
    assert.doesNotMatch(codex, /mcp_servers\.\$\{s\.id\}\]/);
    assert.match(codex, /export function renderCodexProfile\(settings: Settings\): string/);
  });
});
