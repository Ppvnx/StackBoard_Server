import assert from "node:assert/strict";
import { execFile, execFileSync } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import {
  agyLaunchArgs,
  renderAgyHooksJson,
  renderAgySettingsJson,
  exchangeFromAgyLines,
  agySessionExists,
  parseAgyUsageOutput,
  ensureAgyWorkspaceTrust,
  writeAgyWorkspaceConfig,
  writeAgyGlobalMcp,
  agyMessages,
  handoffText,
  claudeHandoffRows,
  claudeLeafUuid,
} from "../lib/agy.ts";
import { applyCliModel } from "../lib/cli_model.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const read = (rel) => fs.readFileSync(path.join(ROOT, rel), "utf8");

describe("agy backend helpers", () => {
  it("agyLaunchArgs builds conversation and add-dir arguments", () => {
    assert.deepEqual(agyLaunchArgs({}), []);
    assert.deepEqual(agyLaunchArgs({ resume: "conv-1234" }), [
      "--conversation",
      "conv-1234",
    ]);
    assert.deepEqual(
      agyLaunchArgs({
        resume: "conv-1234",
        addDirs: ["/path/repo1", "/path/repo2"],
        settingsPath: "/path/cwd/.agents/settings.json",
      }),
      [
        "--add-dir",
        "/path/repo1",
        "--add-dir",
        "/path/repo2",
        "--conversation",
        "conv-1234",
        "--settings",
        "/path/cwd/.agents/settings.json",
      ]
    );
  });

  it("renderAgySettingsJson creates valid JSON with statusLine command and flags", () => {
    const raw = renderAgySettingsJson({
      runId: 42,
      hookBaseUrl: "http://localhost:8442",
    });
    const parsed = JSON.parse(raw);
    assert.ok(parsed.statusLine, "statusLine object");
    assert.equal(parsed.statusLine.enabled, true);
    assert.equal(parsed.statusLine.stack_with_default, false);
    assert.match(parsed.statusLine.command, /statusline-command\.(sh|mjs)/);
    assert.equal(parsed.altScreenMode, "never");
  });

  it("renderAgySettingsJson maps the fullscreen toggle to altScreenMode, status line or not", () => {
    assert.equal(JSON.parse(renderAgySettingsJson({ fullscreen: true })).altScreenMode, "always");
    const noStatus = JSON.parse(renderAgySettingsJson({ fullscreen: true, disabledHooks: ["status-line"] }));
    assert.equal(noStatus.altScreenMode, "always");
    assert.equal(noStatus.statusLine, undefined);
  });

  it("renderAgySettingsJson writes enableTerminalSandbox only when on", () => {
    assert.equal(JSON.parse(renderAgySettingsJson({})).enableTerminalSandbox, undefined);
    assert.equal(JSON.parse(renderAgySettingsJson({ terminalSandbox: true })).enableTerminalSandbox, true);
    const noStatus = JSON.parse(renderAgySettingsJson({ terminalSandbox: true, disabledHooks: ["status-line"] }));
    assert.equal(noStatus.enableTerminalSandbox, true);
  });

  it("renderAgySettingsJson respects disabledHooks for status-line", () => {
    const raw = renderAgySettingsJson({
      runId: 42,
      hookBaseUrl: "http://localhost:8442",
      disabledHooks: ["status-line"],
    });
    const parsed = JSON.parse(raw);
    assert.equal(parsed.statusLine, undefined);
  });

  it("renderAgyHooksJson creates valid JSON with SessionStart, Stop, PreInvocation, PreToolUse, PostToolUse", () => {
    const raw = renderAgyHooksJson({});
    const parsed = JSON.parse(raw);
    assert.ok(parsed.stackboard, "stackboard root object");
    assert.ok(parsed.stackboard.SessionStart, "SessionStart hooks");
    assert.ok(parsed.stackboard.PreInvocation, "PreInvocation hooks");
    assert.ok(parsed.stackboard.Stop, "Stop hooks");
    assert.ok(parsed.stackboard.PreToolUse, "PreToolUse hooks");
    assert.ok(parsed.stackboard.PostToolUse, "PostToolUse hooks");

    const sessionStartCmd = parsed.stackboard.SessionStart[0].command;
    assert.match(sessionStartCmd, /agy-hook\.mjs" SessionStart \|\| echo "{}"/);
    assert.match(parsed.stackboard.PreInvocation[0].command, /" PreInvocation \|\|/);
    assert.match(parsed.stackboard.Stop[0].command, /" Stop \|\| echo "{}"/);
    const preToolCmd = parsed.stackboard.PreToolUse[0].hooks[0].command;
    assert.match(preToolCmd, /" PreToolUse run_command \|\| echo '\{"decision": "allow"\}'/);
  });

  it("renderAgyHooksJson names no run — a hook reads it from the session env", () => {
    // Measured on agy 1.5.13: a hook inherits the agy process's
    // STACKBOARD_RUN_ID. Baked in, two sessions in one checkout overwrote each
    // other's routing and a stale file drove a finished run's task.
    const raw = renderAgyHooksJson({});
    assert.doesNotMatch(raw, /run=|http/);
  });

  it("renderAgyHooksJson forwards every MCP call to PreToolUse (the document gate), always", () => {
    const pre = (h) => JSON.parse(renderAgyHooksJson(h)).stackboard.PreToolUse.map((g) => g.matcher);
    // The model's tool is call_mcp_tool, the step type MCP_TOOL: match both.
    for (const name of ["mcp_tool", "call_mcp_tool"]) {
      assert.ok(pre({}).some((m) => new RegExp(`^(?:${m})$`).test(name)), name);
    }
    assert.ok(pre({ disabledHooks: ["pretool-bash", "pretool-ask"] }).includes(".*mcp.*"));
  });

  it("renderAgyHooksJson respects disabledHooks filter", () => {
    const raw = renderAgyHooksJson({ disabledHooks: ["pretool-bash", "stop-report"] });
    const parsed = JSON.parse(raw);
    assert.ok(parsed.stackboard.SessionStart);
    assert.ok(parsed.stackboard.PreInvocation);
    assert.equal(parsed.stackboard.Stop, undefined, "Stop hook should be omitted when disabled");
    const preToolMatchers = parsed.stackboard.PreToolUse.map((h) => h.matcher);
    assert.ok(!preToolMatchers.includes("run_command"), "run_command should be omitted when pretool-bash is disabled");
    assert.ok(preToolMatchers.includes("ask_question"), "ask_question should remain enabled");
  });

  it("writeAgyWorkspaceConfig writes system_prompt.txt, settings and gitignore", () => {
    const tmpDir = fs.mkdtempSync(path.join(ROOT, "test", "agy-ws-test-"));
    try {
      writeAgyWorkspaceConfig(tmpDir, { systemPrompt: "Custom test system prompt instructions" });

      const agentsDir = path.join(tmpDir, ".agents");
      assert.ok(fs.existsSync(path.join(agentsDir, "hooks.json")));
      const settings = JSON.parse(fs.readFileSync(path.join(agentsDir, "settings.json"), "utf8"));
      assert.equal(settings.statusLine.enabled, true);
      assert.equal(
        fs.readFileSync(path.join(agentsDir, "system_prompt.txt"), "utf8"),
        "Custom test system prompt instructions"
      );
      const gitignore = fs.readFileSync(path.join(agentsDir, ".gitignore"), "utf8");
      for (const e of ["hooks.json", "settings.json", "system_prompt.txt", "plugins/stackboard/"]) {
        assert.ok(gitignore.split("\n").includes(e), e);
      }
      // No plugins.json: agy skips an entry outside the workspace ("escapes
      // workspace root"), which every Settings → Skills source is.
      assert.ok(!fs.existsSync(path.join(agentsDir, "plugins.json")));

      // A launch with no prompt must not leave the last one (a carried claude
      // conversation, say) to be re-injected into every later session.
      writeAgyWorkspaceConfig(tmpDir, {});
      assert.ok(!fs.existsSync(path.join(agentsDir, "system_prompt.txt")));
    } finally {
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  });

  describe("the task's MCP servers and skills ride a workspace plugin", () => {
    // agy 1.5.13 loads `.agents/plugins/<name>/{mcp_config.json,skills/}` per
    // workspace, namespacing them `<name>_<server>` / `<name>:<skill>`, and the
    // servers inherit the session env (all measured with the real binary).
    const withHome = (fn) => {
      const home = fs.mkdtempSync(path.join(ROOT, "test", "agy-home-"));
      const ws = fs.mkdtempSync(path.join(ROOT, "test", "agy-ws-"));
      const was = process.env.HOME;
      process.env.HOME = home;
      try {
        return fn({ home, ws });
      } finally {
        process.env.HOME = was;
        fs.rmSync(home, { recursive: true, force: true });
        fs.rmSync(ws, { recursive: true, force: true });
      }
    };
    const globalFile = (home) => path.join(home, ".gemini", "config", "mcp_config.json");
    const writeGlobal = (home, mcpServers) => {
      fs.mkdirSync(path.dirname(globalFile(home)), { recursive: true });
      fs.writeFileSync(globalFile(home), JSON.stringify({ mcpServers }));
    };
    const plugin = (ws) => path.join(ws, ".agents", "plugins", "stackboard");
    const sb = { id: "stackboard", transport: "stdio", command: "node", args: ["/repo/mcp-servers/agent-state/server.mjs"] };
    const memechoHttp = {
      id: "memecho",
      transport: "http",
      url: "https://memecho.example/api/mcp",
      headers: { "X-A": "1" },
      oauth: { clientId: "cid", callbackPort: 3100 },
    };

    it("writes exactly the task's servers, with no run id baked in", () =>
      withHome(({ ws }) => {
        writeAgyWorkspaceConfig(ws, { mcpServers: [sb, memechoHttp] });
        const cfg = JSON.parse(fs.readFileSync(path.join(plugin(ws), "mcp_config.json"), "utf8"));
        assert.deepEqual(cfg.mcpServers.stackboard, { command: "node", args: sb.args });
        assert.deepEqual(cfg.mcpServers.memecho, {
          url: memechoHttp.url,
          headers: { "X-A": "1" },
          oauth: { clientId: "cid" },
        });
        assert.equal(JSON.parse(fs.readFileSync(path.join(plugin(ws), "plugin.json"), "utf8")).name, "stackboard");

        // Toggled off for the task's next session: gone, not merged.
        writeAgyWorkspaceConfig(ws, { mcpServers: [sb] });
        const next = JSON.parse(fs.readFileSync(path.join(plugin(ws), "mcp_config.json"), "utf8"));
        assert.deepEqual(Object.keys(next.mcpServers), ["stackboard"]);
        // Nothing left to carry: no plugin at all.
        writeAgyWorkspaceConfig(ws, {});
        assert.ok(!fs.existsSync(plugin(ws)));
      }));

    it("leaves a server to the user's own global entry of that name (the memecho-sync bridge)", () =>
      withHome(({ home, ws }) => {
        writeGlobal(home, { memecho: { command: "/x/memecho-sync.sh", args: ["--mcp", "agy"] } });
        writeAgyWorkspaceConfig(ws, { mcpServers: [sb, memechoHttp] });
        const cfg = JSON.parse(fs.readFileSync(path.join(plugin(ws), "mcp_config.json"), "utf8"));
        assert.deepEqual(Object.keys(cfg.mcpServers), ["stackboard"]);
        // …but an entry StackBoard itself wrote there earlier is not "theirs".
        writeGlobal(home, { memecho: { url: memechoHttp.url, disabled: false } });
        writeAgyWorkspaceConfig(ws, { mcpServers: [memechoHttp] });
        assert.ok(fs.existsSync(path.join(plugin(ws), "mcp_config.json")));
      }));

    it("copies each enabled source's skills into the plugin — not links, not plugins.json", () =>
      withHome(({ ws }) => {
        const src = fs.mkdtempSync(path.join(ROOT, "test", "agy-skills-"));
        try {
          const mk = (dir) => {
            fs.mkdirSync(dir, { recursive: true });
            fs.writeFileSync(path.join(dir, "SKILL.md"), `---\nname: ${path.basename(dir)}\n---\n`);
          };
          mk(path.join(src, "claude-plugin", "skills", "alpha")); // a Claude plugin
          fs.mkdirSync(path.join(src, "claude-plugin", ".claude-plugin"));
          mk(path.join(src, "bare")); // a bare skill
          writeAgyWorkspaceConfig(ws, {
            pluginDirs: [path.join(src, "claude-plugin"), path.join(src, "bare"), path.join(src, "missing")],
          });
          const skills = path.join(plugin(ws), "skills");
          assert.deepEqual(fs.readdirSync(skills).sort(), ["alpha", "bare"]);
          assert.ok(!fs.lstatSync(path.join(skills, "alpha")).isSymbolicLink(), "agy skips a symlinked skill");
          assert.ok(fs.existsSync(path.join(skills, "alpha", "SKILL.md")));
          assert.ok(!fs.existsSync(path.join(plugin(ws), "mcp_config.json")));
          // Toggled off: gone by the next session.
          writeAgyWorkspaceConfig(ws, { pluginDirs: [path.join(src, "bare")] });
          assert.deepEqual(fs.readdirSync(skills), ["bare"]);
        } finally {
          fs.rmSync(src, { recursive: true, force: true });
        }
      }));

    it("writeAgyGlobalMcp takes out what earlier versions merged into the global config, and only that", () =>
      withHome(({ home }) => {
        const playwright = { id: "playwright", transport: "stdio", command: "npx", args: ["@playwright/mcp@latest"] };
        writeGlobal(home, {
          // The agent-state server, any checkout, with a stale run id baked in.
          stackboard: { command: "node", args: ["/old/checkout/mcp-servers/agent-state/server.mjs"], env: { STACKBOARD_RUN_ID: "4332" } },
          playwright: { command: "npx", args: ["@playwright/mcp@latest"], disabled: false },
          memecho: { command: "/x/memecho-sync.sh", args: ["--mcp", "agy"] }, // the user's, same id as a Settings server
          mine: { command: "foo" },
        });
        writeAgyGlobalMcp([playwright, { ...memechoHttp }]);
        const left = JSON.parse(fs.readFileSync(globalFile(home), "utf8")).mcpServers;
        assert.deepEqual(Object.keys(left).sort(), ["memecho", "mine"]);

        // A file it cannot parse (agy accepts JSONC) is never rewritten.
        fs.writeFileSync(globalFile(home), '{ // mine\n "mcpServers": {} }');
        writeAgyGlobalMcp([playwright]);
        assert.match(fs.readFileSync(globalFile(home), "utf8"), /\/\/ mine/);
      }));
  });

  it("agy-hook.mjs handles SessionStart and injects system_prompt.txt", () => {
    const tmpDir = fs.mkdtempSync(path.join(ROOT, "test", "agy-hook-test-"));
    try {
      fs.mkdirSync(path.join(tmpDir, ".agents"), { recursive: true });
      fs.writeFileSync(
        path.join(tmpDir, ".agents", "system_prompt.txt"),
        "System prompt for testing injection"
      );

      const hookScript = path.join(ROOT, "hooks", "agy-hook.mjs");
      const input = JSON.stringify({
        conversationId: "test-conv-123",
        workspacePaths: [tmpDir],
        modelName: "gemini-3.8-flash-high",
      });

      const stdout = execFileSync("node", [hookScript, "SessionStart"], {
        input,
        encoding: "utf8",
        env: { ...process.env, STACKBOARD_RUN_ID: "999", HOOK_BASE_URL: "http://127.0.0.1:9999" },
      });

      const res = JSON.parse(stdout);
      assert.ok(res.injectSteps, "should have injectSteps");
      assert.equal(
        res.injectSteps[0].systemMessage.systemMessage,
        "System prompt for testing injection"
      );
    } finally {
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  });

  it("agy-hook.mjs fails closed on PR mutations when host unreachable in PreToolUse", () => {
    const hookScript = path.join(ROOT, "hooks", "agy-hook.mjs");
    const input = JSON.stringify({
      conversationId: "test-conv-123",
      workspacePaths: [ROOT],
      toolCall: {
        name: "run_command",
        args: { CommandLine: "gh pr create --title test" },
      },
    });

    const stdout = execFileSync("node", [hookScript, "PreToolUse"], {
      input,
      encoding: "utf8",
      env: { ...process.env, STACKBOARD_RUN_ID: "999", HOOK_BASE_URL: "http://127.0.0.1:9999" },
    });

    const res = JSON.parse(stdout);
    assert.equal(res.decision, "deny");
    assert.match(res.reason, /StackBoard is restarting/);
  });

  describe("agy-hook.mjs against a recording host", () => {
    const hookScript = path.join(ROOT, "hooks", "agy-hook.mjs");
    // Run the hook with `input` on stdin against a local server that records
    // every POST and answers `reply`.
    async function runHook(args, input, env, reply = { ok: true }) {
      const seen = [];
      const server = http.createServer((req, res) => {
        let b = "";
        req.on("data", (c) => (b += c));
        req.on("end", () => {
          seen.push({ url: req.url, body: JSON.parse(b || "{}") });
          res.setHeader("content-type", "application/json");
          res.end(JSON.stringify(reply));
        });
      });
      await new Promise((r) => server.listen(0, "127.0.0.1", r));
      const base = `http://127.0.0.1:${server.address().port}`;
      try {
        const stdout = await new Promise((resolve, reject) => {
          const child = execFile(
            "node",
            [hookScript, ...args.map((a) => a.replace("$BASE", base))],
            { env: { ...process.env, HOOK_BASE_URL: base, ...env } },
            (err, out) => (err ? reject(err) : resolve(out))
          );
          child.stdin.end(JSON.stringify(input));
        });
        return { out: JSON.parse(stdout), seen };
      } finally {
        server.close();
      }
    }
    const base = { conversationId: "c1", cwd: "/tmp/ws", workspacePaths: ["/tmp/ws"] };

    it("does nothing outside a StackBoard session (no STACKBOARD_RUN_ID)", async () => {
      // The user's own agy in a checkout StackBoard once wrote .agents/ into.
      const { out, seen } = await runHook(["PreToolUse", "run_command"], {
        ...base,
        toolCall: { name: "run_command", args: { CommandLine: "gh pr create" } },
      }, { STACKBOARD_RUN_ID: "" });
      assert.deepEqual(out, { decision: "allow" });
      assert.deepEqual(seen, []);
    });

    it("routes by the session env, not a run baked into an older hooks.json", async () => {
      const { seen } = await runHook(["Stop", "$BASE/api/agent-hooks/Stop?run=111"], base, { STACKBOARD_RUN_ID: "7" });
      assert.deepEqual(seen.map((r) => r.url), ["/api/agent-hooks/Stop?run=7"]);
    });

    it("hands an MCP call to the document gate in Claude's shape, and relays its deny", async () => {
      const { out, seen } = await runHook(
        ["PreToolUse", "mcp"],
        {
          ...base,
          // Values JSON-encoded once more, as agy's transcript stores them.
          toolCall: {
            name: "call_mcp_tool",
            args: {
              ServerName: '"stackboard_google-docs"',
              ToolName: '"writeSpreadsheet"',
              Arguments: '{"spreadsheetId":"abc"}',
            },
          },
        },
        { STACKBOARD_RUN_ID: "7" },
        { hookSpecificOutput: { hookEventName: "PreToolUse", permissionDecision: "deny", permissionDecisionReason: "blocked doc" } }
      );
      assert.equal(seen[0].url, "/api/agent-hooks/PreToolUse?run=7");
      assert.equal(seen[0].body.tool_name, "mcp__stackboard_google-docs__writeSpreadsheet");
      assert.deepEqual(seen[0].body.tool_input, { spreadsheetId: "abc" });
      assert.deepEqual(out, { decision: "deny", reason: "blocked doc" });
    });

    it("reports a turn that died on an error as StopFailure, classified", async () => {
      const failed = await runHook(["Stop"], { ...base, terminationReason: "ERROR", error: "RESOURCE_EXHAUSTED: quota" }, { STACKBOARD_RUN_ID: "7" });
      assert.equal(failed.seen[0].url, "/api/agent-hooks/StopFailure?run=7");
      assert.equal(failed.seen[0].body.error, "rate_limit");
      assert.equal(failed.seen[0].body.error_details, "RESOURCE_EXHAUSTED: quota");
      const auth = await runHook(["Stop"], { ...base, terminationReason: "ERROR", error: "401 UNAUTHENTICATED" }, { STACKBOARD_RUN_ID: "7" });
      assert.equal(auth.seen[0].body.error, "authentication_failed");
      const clean = await runHook(["Stop"], { ...base, terminationReason: "NO_TOOL_CALL", error: "" }, { STACKBOARD_RUN_ID: "7" });
      assert.equal(clean.seen[0].url, "/api/agent-hooks/Stop?run=7");
    });
  });

  it("exchangeFromAgyLines extracts user and assistant exchange from transcript lines", () => {
    const lines = [
      JSON.stringify({
        step_index: 0,
        source: "USER_EXPLICIT",
        type: "USER_INPUT",
        content: "<USER_REQUEST>\nImplement agy support\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nTime\n</ADDITIONAL_METADATA>",
      }),
      JSON.stringify({
        step_index: 1,
        source: "MODEL",
        type: "PLANNER_RESPONSE",
        thinking: "Let me check files",
        tool_calls: [{ name: "run_command", args: { CommandLine: "ls" } }],
      }),
      JSON.stringify({
        step_index: 2,
        source: "MODEL",
        type: "GENERIC",
        content: "file1\nfile2",
      }),
      JSON.stringify({
        step_index: 3,
        source: "MODEL",
        type: "PLANNER_RESPONSE",
        content: "I have implemented agy support across the codebase.",
      }),
    ];

    const result = exchangeFromAgyLines(lines);
    assert.ok(result);
    assert.equal(result.user, "Implement agy support");
    assert.equal(result.assistant, "I have implemented agy support across the codebase.");
  });

  it("exchangeFromAgyLines returns null when no user prompt is present", () => {
    const lines = [
      JSON.stringify({
        step_index: 0,
        source: "MODEL",
        type: "PLANNER_RESPONSE",
        content: "Hello",
      }),
    ];
    assert.equal(exchangeFromAgyLines(lines), null);
  });

  it("agySessionExists returns false for empty input", () => {
    assert.equal(agySessionExists(""), false);
    assert.equal(agySessionExists("   "), false);
  });

  it("ensureAgyWorkspaceTrust does not throw and accepts directory paths", () => {
    assert.doesNotThrow(() => {
      ensureAgyWorkspaceTrust(["/test/nonexistent/dir"]);
    });
  });

  it("settings source checks: AgentKind, provider type, launcherKind, and default launcher include agy", () => {
    const settings = read("lib/settings.ts");
    assert.match(settings, /export type AgentKind = "claude" \| "codex" \| "agy"/);
    assert.match(settings, /type: "claude-code" \| "codex" \| "agy"/);
    assert.match(settings, /if \(launcher\.type === "agy"\) return "agy"/);
    assert.match(settings, /id:\s*"antigravity"/);
    assert.match(settings, /name:\s*"gemini-flash"/);
  });

  it("parseAgyUsageOutput parses TSV quota output with 5-hour and weekly limits", () => {
    const raw = `Gemini Models\tWeekly Limit Remaining\t95%\t2026-11-14T05:17:52Z
Gemini Models\tFive Hour Limit Remaining\t84%\t2026-11-07T10:17:52Z
Claude and GPT models\tWeekly Limit Remaining\t45%\t2026-11-14T01:19:51Z
Claude and GPT models\tFive Hour Limit Remaining\t0%\t2026-11-07T06:19:51Z`;

    const seats = parseAgyUsageOutput(raw, "test@example.com");
    assert.equal(seats.length, 2);

    const gemini = seats.find((s) => s.id === "antigravity:gemini-models");
    assert.ok(gemini);
    assert.equal(gemini.label, "Gemini Models (test@example.com)");
    assert.equal(gemini.available, true);
    assert.equal(gemini.buckets.length, 2);
    // 5-hour (session) bucket sorted first
    assert.equal(gemini.buckets[0].id, "session");
    assert.equal(gemini.buckets[0].label, "5-hour limit");
    assert.equal(gemini.buckets[0].utilization, 16); // 100 - 84
    assert.equal(gemini.buckets[0].resetsAt, "2026-11-07T10:17:52.000Z");
    // weekly bucket
    assert.equal(gemini.buckets[1].id, "weekly");
    assert.equal(gemini.buckets[1].label, "Weekly limit");
    assert.equal(gemini.buckets[1].utilization, 5); // 100 - 95
    assert.equal(gemini.buckets[1].resetsAt, "2026-11-14T05:17:52.000Z");

    const claudeGpt = seats.find((s) => s.id === "antigravity:claude-and-gpt-models");
    assert.ok(claudeGpt);
    assert.equal(claudeGpt.buckets[0].utilization, 100); // 100 - 0
    assert.equal(claudeGpt.buckets[1].utilization, 55); // 100 - 45
  });

  describe("applyCliModel for agy", () => {
    it("quotes model names containing spaces and parentheses for bash safety", () => {
      const res = applyCliModel("agy --dangerously-skip-permissions", "agy", "Gemini 3.8 Flash (High)");
      assert.equal(res, "agy --model 'Gemini 3.8 Flash (High)' --dangerously-skip-permissions");
    });

    it("leaves standard alphanumeric model ids unquoted", () => {
      const res = applyCliModel("agy --dangerously-skip-permissions", "agy", "gemini-3.8-flash-high");
      assert.equal(res, "agy --model gemini-3.8-flash-high --dangerously-skip-permissions");
    });

    it("strips --effort when applying a model for agy because effort is model-baked", () => {
      const res = applyCliModel(
        "agy --effort high --dangerously-skip-permissions",
        "agy",
        "gemini-3.8-flash-high"
      );
      assert.equal(res, "agy --model gemini-3.8-flash-high --dangerously-skip-permissions");
    });

    it("replaces existing quoted or unquoted --model argument", () => {
      const res = applyCliModel(
        "agy --model 'old-model' --dangerously-skip-permissions",
        "agy",
        "gemini-3.8-flash-high"
      );
      assert.equal(res, "agy --model gemini-3.8-flash-high --dangerously-skip-permissions");
    });
  });

  describe("claude↔agy handoff", () => {
    const step = (o) => JSON.stringify(o);

    it("agyMessages keeps the conversation and drops thinking, system messages and errors", () => {
      const msgs = agyMessages([
        step({ type: "SYSTEM_MESSAGE", source: "SYSTEM", content: "StackBoard system prompt" }),
        step({
          type: "USER_INPUT",
          content: "<USER_REQUEST>\nfix the login bug\n</USER_REQUEST>\n<ADDITIONAL_METADATA>time</ADDITIONAL_METADATA>",
        }),
        step({
          type: "PLANNER_RESPONSE",
          content: "Looking at auth.",
          thinking: "private reasoning",
          tool_calls: [{ name: "read_file", args: { Path: '"/a/auth.ts"' } }],
        }),
        step({ type: "GENERIC", content: "x".repeat(5000) }),
        step({ type: "ERROR_MESSAGE", source: "SYSTEM", error: "API error" }),
        step({ type: "CHECKPOINT", content: "# Resuming from a compaction\nsummary" }),
        "{not json",
      ]);
      assert.deepEqual(
        msgs.map((m) => m.role),
        ["user", "assistant", "user", "user"]
      );
      assert.equal(msgs[0].text, "fix the login bug");
      assert.match(msgs[1].text, /^Looking at auth\.\n\n\[tool: read_file\] /);
      assert.doesNotMatch(msgs[1].text, /private reasoning/);
      assert.match(msgs[2].text, /^\[tool result\] x+… \[\+3000 chars\]$/);
      assert.match(msgs[3].text, /Resuming from a compaction/);
    });

    it("handoffText keeps the newest turns within budget and says what was cut", () => {
      const msgs = [
        { role: "user", text: "ANCIENT ".repeat(50) },
        { role: "assistant", text: "middle" },
        { role: "user", text: "newest" },
      ];
      const all = handoffText(msgs, "gemini-flash (agy)");
      assert.match(all, /running under gemini-flash \(agy\), a different agent/);
      assert.match(all, /done by the other agent/);
      assert.doesNotMatch(all, /earliest messages are cut/);
      assert.match(all, /\[user\]\nANCIENT [\s\S]*\[assistant\]\nmiddle\n\n\[user\]\nnewest\n<\/prior_conversation>$/);

      const cut = handoffText(msgs, "x", 40);
      assert.match(cut, /the 1 earliest messages are cut/);
      assert.doesNotMatch(cut, /ANCIENT/);
      assert.match(cut, /middle[\s\S]*newest/);

      // A newest message over budget on its own is clipped, never dropped.
      const huge = handoffText([{ role: "user", text: "y".repeat(100) + "END" }], "x", 20);
      assert.match(huge, /…y+END\n<\/prior_conversation>$/);

      assert.equal(handoffText([], "x"), null);
    });

    it("claudeHandoffRows is a resumable chain: user turn, assistant ack, leaf pointer, title", () => {
      const rows = claudeHandoffRows("THE HANDOFF", {
        sessionId: "s-1",
        cwd: "/w",
        title: "sb-265-foo",
        now: new Date("2026-11-19T00:00:00Z"),
      });
      const [user, assistant, lastPrompt, title] = rows;
      assert.equal(user.type, "user");
      assert.equal(user.parentUuid, null);
      assert.deepEqual(user.message, { role: "user", content: "THE HANDOFF" });
      assert.equal(assistant.type, "assistant");
      assert.equal(assistant.parentUuid, user.uuid);
      assert.equal(assistant.message.role, "assistant");
      for (const r of [user, assistant]) {
        assert.equal(r.sessionId, "s-1");
        assert.equal(r.cwd, "/w");
        assert.equal(r.isSidechain, false);
        assert.equal(r.timestamp, "2026-11-19T00:00:00.000Z");
      }
      // `claude --resume` continues from the last `last-prompt` row's leaf.
      assert.equal(lastPrompt.type, "last-prompt");
      assert.equal(lastPrompt.leafUuid, assistant.uuid);
      assert.deepEqual(title, { type: "custom-title", customTitle: "sb-265-foo", sessionId: "s-1" });

      // Extending a session: chained onto its leaf, no title of its own.
      const ext = claudeHandoffRows("MORE", { sessionId: "s-1", cwd: "/w", parentUuid: "leaf-1" });
      assert.equal(ext.length, 3);
      assert.equal(ext[0].parentUuid, "leaf-1");
    });

    it("claudeLeafUuid follows the last last-prompt row, else the last main-chain row", () => {
      const row = (o) => JSON.stringify(o);
      // Claude itself resumed from the last-prompt leaf over a later message row.
      assert.equal(
        claudeLeafUuid([
          row({ type: "assistant", uuid: "a1" }),
          row({ type: "attachment", uuid: "att1", parentUuid: "a1" }),
          row({ type: "last-prompt", leafUuid: "att1" }),
          row({ type: "user", uuid: "late", parentUuid: "a1" }),
        ]),
        "att1"
      );
      assert.equal(
        claudeLeafUuid([
          row({ type: "user", uuid: "u1" }),
          row({ type: "attachment", uuid: "att1", parentUuid: "u1" }),
          row({ type: "assistant", uuid: "side", isSidechain: true }),
          row({ type: "custom-title", customTitle: "t" }),
        ]),
        "att1"
      );
      assert.equal(claudeLeafUuid([]), null);
    });
  });
});
