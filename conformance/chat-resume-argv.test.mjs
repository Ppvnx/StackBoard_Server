/**
 * A Toolbox chat owns its Claude session id, and resumes by it.
 *
 * A chat is in-memory: `chatManager`'s `id` is a process-local counter and
 * means nothing after a restart. But every Claude session has a UUID, and this
 * is the one spawn site that used to let Claude pick it — so a pane the host
 * outlived came back as a blank prompt, with the conversation still sitting in
 * the project pool and nothing naming it. The host mints the UUID and pins it
 * with `--session-id`; the client stores it with the pane's place in the tree
 * and hands it back as `resume`.
 *
 * A SOURCE pin, like test/codex-launch-argv.test.mjs: `lib/chat.ts` imports
 * node-pty and the Next-resolved settings, so it cannot be imported here — and
 * exercising the decision for real would mean spawning an agent, which
 * test/api-v2/sessions.test.mjs explains why this suite never does.
 */
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const chat = fs.readFileSync(path.join(ROOT, "lib/chat.ts"), "utf8");

describe("a toolbox chat owns a resumable session id", () => {
  it("mints a UUID and pins it with --session-id when there is nothing to resume", () => {
    assert.match(chat, /claudeSessionId = randomUUID\(\);/);
    assert.match(chat, /args\.push\("--session-id", claudeSessionId\);/);
  });

  it("resumes ONLY a transcript that is still in the project pool", () => {
    // `--resume` on an id Claude cannot find pops its picker instead of
    // failing, which would wedge the pane rather than start it. Same rule
    // lib/aux_sessions.ts spawns under, same reason.
    assert.match(
      chat,
      /if \(resume && existsSync\(join\(poolDirForCwd\(cwd\), `\$\{resume\}\.jsonl`\)\)\)/,
      "the resume must be gated on the transcript existing"
    );
  });

  it("reports the id it pinned, so a client can hand it back", () => {
    // list() is what `toChat` reads: a UUID the host keeps to itself resumes
    // nothing, because the chat it belongs to is the thing that dies.
    const listAt = chat.indexOf("  list(): Array<");
    assert.ok(listAt > 0, "no list() to read");
    assert.match(chat.slice(listAt), /\| "claudeSessionId"/, "list() must carry the id");
  });
});

/**
 * A chat pane's Last-prompt bar is the same three-part seam the aux panes have,
 * and the parts are in three different files: the hook names the id in its URL,
 * the spawn puts that id in the env the hook expands, and the route reads it.
 * Break any one and the bar silently stays empty — nothing errors.
 */
describe("a toolbox chat records its last prompt", () => {
  const hooks = fs.readFileSync(path.join(ROOT, "hooks/chat-settings.json"), "utf8");
  const route = fs.readFileSync(path.join(ROOT, "app/api/aux-hooks/[event]/route.ts"), "utf8");

  it("posts UserPromptSubmit with the chat's own id", () => {
    assert.match(hooks, /aux-hooks\/UserPromptSubmit\?chat=\$STACKBOARD_CHAT_ID/);
  });

  it("stamps that id into the session's env, before the spawn", () => {
    assert.match(chat, /launcherEnv\.STACKBOARD_CHAT_ID = String\(id\);/);
    assert.ok(
      chat.indexOf("STACKBOARD_CHAT_ID") < chat.indexOf("const pty = spawn("),
      "the id must be minted and stamped before the spawn that reads the env"
    );
  });

  it("the hook sink takes ?chat= and answers it off chatManager", () => {
    assert.match(route, /query\.get\("chat"\)/);
    assert.match(route, /chatManager\.setLastPrompt\(chatId,/);
  });

  it("serves the prompt on the chat, live", () => {
    const listAt = chat.indexOf("  list(): Array<");
    assert.match(chat.slice(listAt), /\| "lastUserPrompt"/, "list() must carry the prompt");
    assert.match(chat, /eventBus\.emit\("chat\.changed"/, "the bar cannot update without a frame");
  });
});
/**
 * Resuming by the id we PINNED is not the same as resuming by the id the pane
 * is on. Claude rotates its session: `/clear` starts a fresh conversation under
 * a new uuid, and so does a `--resume` it forks — so the pane's stored id ends
 * up naming a transcript that stopped at the rotation, and the next entry
 * "resumes" into work that is no longer there. Every hook payload carries the
 * live `session_id`; the managed run has re-stamped off it all along
 * (setRunClaudeSessionId). These are the pane sinks doing the same.
 */
describe("a pane re-stamps the session id Claude is actually on", () => {
  const route = fs.readFileSync(path.join(ROOT, "app/api/aux-hooks/[event]/route.ts"), "utf8");
  const aux = fs.readFileSync(path.join(ROOT, "lib/aux_sessions.ts"), "utf8");

  it("reads the live session_id off the payload", () => {
    assert.match(route, /const liveSessionId = fieldOf\(body, "session_id"\);/);
  });

  it("hands it to BOTH panes, not just the one the bug was reported on", () => {
    assert.match(route, /chatManager\.setClaudeSessionId\(chatId, liveSessionId\)/);
    assert.match(route, /auxManager\.setClaudeSessionId\(auxId, liveSessionId\)/);
  });

  it("the chat fans the new id out — the client holds the only durable copy", () => {
    const at = chat.indexOf("  setClaudeSessionId(");
    assert.ok(at > 0, "chatManager has no setClaudeSessionId");
    const body = chat.slice(at, chat.indexOf("\n  }", at));
    assert.match(body, /s\.claudeSessionId = uuid;/);
    assert.match(body, /eventBus\.emit\("chat\.changed"/, "a client that is not told still resumes the old id");
  });

  it("the aux pane writes it to its row, where the next spawn reads it", () => {
    const at = aux.indexOf("  setClaudeSessionId(");
    assert.ok(at > 0, "auxManager has no setClaudeSessionId");
    assert.match(aux.slice(at, aux.indexOf("\n  }", at)), /setAuxClaudeSessionId\(id, uuid\)/);
  });
});

/**
 * BBot Chat is a chat spawned AS the `bbot` agent. Its definition is the whole
 * of what it knows (the system prompt is its CLI context), it is ONE continuing
 * conversation, and its page has to learn when it dies.
 */
describe("an agent chat (BBot)", () => {
  it("appends the agent's system prompt and its tool restraints", () => {
    assert.match(chat, /"--append-system-prompt",\s*agent\.system_prompt,\s*\.\.\.buildSessionRestraintArgs\(agent, settings, kind\)/);
  });

  it("runs in StackBoard's own checkout, falling back to a cwd of its own", () => {
    assert.match(chat, /const cwd = agent \? agentChatCwd\(opts\.agent!\) :/);
    assert.match(chat, /JSON\.parse\(readFileSync\([^)]*join\([^)]*root, "bundle\.json"\), "utf8"\)\)\.source/);
    assert.match(chat, /join\(\/\* turbopackIgnore: true \*\/ homedir\(\), "\.stackboard", `\$\{agent\}-cwd`\)/);
  });

  // The checkout's pool holds every sibling session, so "newest" would be theirs.
  it("is named BBot-chat, and resumes by that name — never the pool's newest", () => {
    assert.match(chat, /bbot: "BBot-chat"/);
    assert.match(chat, /else if \(sessionName && resolveLocalResume\(cwd, sessionName\) === "resume"\) \{[^}]*args\.push\("--resume", sessionName\);/);
    assert.match(chat, /args\.push\("--session-id", claudeSessionId\);\s*if \(sessionName\) args\.push\("--name", sessionName\);/);
    assert.doesNotMatch(chat, /newestTranscript/);
  });

  it("pre-trusts its cwd — Claude's trust dialog defaults to \"No, exit\"", () => {
    assert.match(chat, /ensureClaudeFolderTrust\(\[cwd\], settings\.token_saving\.claude_diff_panel\)/);
    assert.ok(
      chat.indexOf("ensureClaudeFolderTrust([cwd]") < chat.indexOf("const pty = spawn("),
      "trust has to be on disk before the spawn reads it"
    );
  });

  it("refuses a switched-off agent and a non-Claude launcher, rather than a bare chat", () => {
    assert.match(chat, /if \(opts\.agent && !agent\?\.enabled\)/);
    assert.match(chat, /if \(agent && kind !== "claude"\)/);
  });

  it("announces an exit AFTER dropping the session, so the refetch no longer lists it", () => {
    const at = chat.indexOf("pty.onExit(() => {");
    const body = chat.slice(at, chat.indexOf("\n    });", at));
    assert.ok(body.indexOf("this.sessions.delete(id)") < body.indexOf('eventBus.emit("chat.changed"'), body);
  });
});
