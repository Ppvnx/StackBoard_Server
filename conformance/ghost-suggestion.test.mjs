/**
 * A dim ghost autosuggestion in Claude Code's composer must not reach an agent
 * as text the user typed.
 *
 * The TUI renders its recalled-prompt suggestion — accepted with →, never typed
 * and possibly never submitted — as `❯ ` + SGR 2 (dim). Dim is the ONLY
 * difference on screen from real input, and `translateToString` drops styling,
 * so the flattened buffer every non-emulator consumer reads (the Manager's
 * triage context, lib/ireSummary, `?format=text`) used to show a stale ghost as
 * the user's live words — a Manager treated a leftover "approve it" as a
 * standing instruction. Bytes here are taken verbatim from live sessions.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { renderBufferToText } from "../lib/render_buffer.ts";

const COLS = 60;
const DIM = (s) => `\x1b[2m${s}\x1b[22m`;
// `❯` + U+00A0, exactly as the TUI writes the composer prefix.
const composer = (body) => `❯\xa0${body}\x1b[K`;
const render = (body) => renderBufferToText(composer(body), COLS, 24);

describe("ghost autosuggestion in the flattened buffer", () => {
  it("labels dim recalled text as not typed by the user", async () => {
    const text = await render(DIM("approve it"));
    assert.match(text, /ghost autosuggestion/);
    assert.match(text, /NOT typed by the user/);
    // The words survive — an agent may still read them as a hint.
    assert.match(text, /"approve it"/);
    // And never as a bare prompt line that reads like live input.
    assert.doesNotMatch(text, /^❯ approve it$/m);
  });

  it("leaves text the user actually typed exactly as it rendered", async () => {
    const text = await render("let's wait for argocd to be fixed");
    assert.equal(text, "❯\xa0let's wait for argocd to be fixed");
  });

  it("leaves a partly-dim line alone — any lit cell means real input", async () => {
    // What a user typing over a suggestion looks like: lit prefix, dim tail.
    const text = await render(`approve${DIM(" it")}`);
    assert.equal(text, "❯\xa0approve it");
  });

  it("leaves an empty composer alone", async () => {
    assert.equal(await render(""), "❯\xa0");
  });

  it("does not touch dim text that is not a composer line", async () => {
    const text = await renderBufferToText(`  ${DIM("Brewed for 1m 47s")}\x1b[K`, COLS, 24);
    assert.equal(text, "  Brewed for 1m 47s");
  });
});
