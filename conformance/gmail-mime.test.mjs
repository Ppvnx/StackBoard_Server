/**
 * lib/gmail_mime.mjs — the Gmail thread parser, pinned against a synthetic
 * `threads.get` payload so it needs no Google account: a Google Docs
 * comment-mention notification (multipart/alternative, html-only content in
 * practice), a plain reply from the user, and an attachment that must be
 * skipped. No host, no network, no DB.
 */
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  buildReplyMime,
  buildThreadContext,
  decodeEntities,
  extractBodies,
  htmlToText,
  parseAddress,
  parseAddressList,
  parseThread,
  replyRecipients,
  replySubject,
  senderTriggersActionItems,
} from "../lib/gmail_mime.mjs";

const b64url = (s) => Buffer.from(s, "utf8").toString("base64url");

const DOC_HTML = `<html><head><style>body{font:12px}</style></head><body>
<table><tr><td><p>Grace Hopper mentioned you in a comment in <b>Q4 Ingestion Plan</b></p>
<blockquote>&quot;@robin can you confirm the retry budget for the CDP path?&quot;</blockquote>
<a href="https://docs.google.com/document/d/abc123/edit?disco=AAAA">Open</a>
<a href="https://docs.google.com/document/d/abc123/edit?disco=AAAA">https://docs.google.com/document/d/abc123/edit?disco=AAAA</a>
</td></tr></table><script>track()</script></body></html>`;

const THREAD = {
  id: "19a1b2c3d4e5f6a7",
  historyId: "4242",
  snippet: "Grace Hopper mentioned you in a comment",
  messages: [
    {
      id: "m1",
      threadId: "19a1b2c3d4e5f6a7",
      labelIds: ["UNREAD", "INBOX"],
      internalDate: "1760000000000",
      snippet: "Grace Hopper mentioned you in a comment in &quot;Q4 Ingestion Plan&quot;",
      payload: {
        mimeType: "multipart/alternative",
        headers: [
          { name: "From", value: "Grace Hopper (Google Docs) <comments-noreply@docs.google.com>" },
          { name: "Message-Id", value: "<abc123@docs.google.com>" },
          { name: "Reply-To", value: "Grace Hopper <grace@example.com>" },
          { name: "To", value: "Robin Vale <robin@example.com>" },
          { name: "Cc", value: '"Hopper, Grace" <grace@example.com>, ops@example.com' },
          { name: "Subject", value: "Q4 Ingestion Plan - Grace Hopper mentioned you in a comment" },
        ],
        parts: [
          { mimeType: "text/html", body: { data: b64url(DOC_HTML) } },
          { mimeType: "image/png", filename: "logo.png", body: { attachmentId: "att1", size: 100 } },
        ],
      },
    },
    {
      id: "m2",
      threadId: "19a1b2c3d4e5f6a7",
      labelIds: ["SENT"],
      internalDate: "1760003600000",
      snippet: "Yes, 3 retries.",
      payload: {
        mimeType: "multipart/mixed",
        headers: [
          { name: "From", value: "robin@example.com" },
          { name: "To", value: "comments-noreply@docs.google.com" },
          { name: "Subject", value: "Re: Q4 Ingestion Plan" },
        ],
        parts: [
          {
            mimeType: "multipart/alternative",
            parts: [
              { mimeType: "text/plain", body: { data: b64url("Yes, 3 retries.\r\n") } },
              { mimeType: "text/html", body: { data: b64url("<p>Yes, 3 retries.</p>") } },
            ],
          },
          { mimeType: "text/plain", filename: "notes.txt", body: { data: b64url("ATTACHED") } },
        ],
      },
    },
  ],
};

describe("gmail_mime", () => {
  it("parses display-name and bare addresses", () => {
    assert.deepEqual(parseAddress('"Ada Lovelace" <Ada@Example.com>'), {
      name: "Ada Lovelace",
      email: "ada@example.com",
    });
    assert.deepEqual(parseAddress("ops@example.com"), { name: null, email: "ops@example.com" });
    assert.equal(parseAddress("not an address"), null);
    assert.deepEqual(
      parseAddressList('"Hopper, Grace" <grace@example.com>, ops@example.com').map((a) => a.email),
      ["grace@example.com", "ops@example.com"]
    );
  });

  it("takes the first text/plain and text/html, skipping attachments and nested wrappers", () => {
    const m2 = extractBodies(THREAD.messages[1].payload);
    assert.equal(m2.text, "Yes, 3 retries.\r\n");
    assert.equal(m2.html, "<p>Yes, 3 retries.</p>");
    const m1 = extractBodies(THREAD.messages[0].payload);
    assert.equal(m1.text, null);
    assert.ok(m1.html.includes("mentioned you"));
  });

  it("renders html to readable text — scripts and styles dropped, links kept once, entities decoded", () => {
    const text = htmlToText(DOC_HTML);
    assert.ok(!text.includes("track()"));
    assert.ok(!text.includes("font:12px"));
    assert.ok(text.includes('"@robin can you confirm the retry budget for the CDP path?"'));
    assert.ok(text.includes("Open (https://docs.google.com/document/d/abc123/edit?disco=AAAA)"));
    // A link whose label IS the url is not doubled.
    assert.equal(text.split("https://docs.google.com/document/d/abc123/edit?disco=AAAA").length, 3);
    assert.equal(decodeEntities("a &amp; b &#39;c&#x27; &nbsp;d"), "a & b 'c'  d");
  });

  it("parses a thread: subject, unread, mine, text fallback from html, dates in ms", () => {
    const t = parseThread(THREAD, "Robin@Example.com");
    assert.equal(t.thread_id, "19a1b2c3d4e5f6a7");
    assert.equal(t.history_id, "4242");
    assert.equal(t.subject, "Q4 Ingestion Plan - Grace Hopper mentioned you in a comment");
    assert.equal(t.link, "https://mail.google.com/mail/u/0/#all/19a1b2c3d4e5f6a7");
    assert.equal(t.snippet, "Yes, 3 retries.");
    assert.equal(t.messages.length, 2);
    const [m1, m2] = t.messages;
    assert.equal(m1.from.email, "comments-noreply@docs.google.com");
    assert.equal(m1.from.name, "Grace Hopper (Google Docs)");
    assert.equal(m1.unread, true);
    assert.equal(m1.mine, false);
    assert.equal(m1.date, 1760000000000);
    assert.ok(m1.text.includes("mentioned you in a comment in Q4 Ingestion Plan"));
    assert.equal(m1.snippet, 'Grace Hopper mentioned you in a comment in "Q4 Ingestion Plan"');
    assert.equal(m2.mine, true);
    assert.equal(m2.unread, false);
    assert.equal(m2.text, "Yes, 3 retries.\r\n");
    assert.deepEqual(m1.cc.map((a) => a.email), ["grace@example.com", "ops@example.com"]);
    assert.equal(m1.message_id, "<abc123@docs.google.com>");
    assert.equal(m1.reply_to.email, "grace@example.com");
    assert.equal(m2.message_id, null);
    assert.equal(m2.reply_to, null);
  });

  it("builds a reply that threads: Reply-To wins, Re: is not doubled, utf-8 survives", () => {
    const [m1] = parseThread(THREAD, "robin@example.com").messages;
    // Reply-To, not From — the noreply address would bounce.
    assert.deepEqual(replyRecipients(m1).map((a) => a.email), ["grace@example.com"]);
    assert.equal(replySubject("Q4 plan"), "Re: Q4 plan");
    assert.equal(replySubject("Re: Q4 plan"), "Re: Q4 plan");

    const raw = buildReplyMime({
      from: { name: "Robin Vale", email: "robin@example.com" },
      to: replyRecipients(m1),
      subject: replySubject("Q4 — plan"),
      text: "3 retries, 30s apart — confirmed.",
      inReplyTo: m1.message_id,
    });
    const [headers, body] = raw.split("\r\n\r\n");
    assert.ok(headers.includes("To: Grace Hopper <grace@example.com>"));
    assert.ok(headers.includes("From: Robin Vale <robin@example.com>"));
    // Non-ASCII subject goes out RFC 2047-encoded, not raw.
    assert.ok(headers.includes("Subject: =?UTF-8?B?"));
    assert.ok(headers.includes("In-Reply-To: <abc123@docs.google.com>"));
    assert.ok(headers.includes("References: <abc123@docs.google.com>"));
    assert.equal(
      Buffer.from(body.replace(/\r\n/g, ""), "base64").toString("utf8"),
      "3 retries, 30s apart — confirmed."
    );
    // A comma in a NAME is quoted (or the header splits into two addresses); the
    // same comma in a SUBJECT is left exactly as it was typed.
    const commas = buildReplyMime({
      from: { name: null, email: "robin@example.com" },
      to: [{ name: "Hopper, Grace", email: "grace@example.com" }],
      subject: "Re: Q4 plan, revisited",
      text: "ok",
      inReplyTo: null,
    });
    assert.ok(commas.includes('To: "Hopper, Grace" <grace@example.com>'));
    assert.ok(commas.includes("Subject: Re: Q4 plan, revisited"));
    // An encoded word is never quoted — the quotes would decode into the name.
    assert.ok(
      buildReplyMime({
        from: { name: null, email: "robin@example.com" },
        to: [{ name: "Grâce, Hopper", email: "grace@example.com" }],
        subject: "x",
        text: "ok",
      }).includes("To: =?UTF-8?B?")
    );

    // No Message-Id to name ⇒ no dangling In-Reply-To; the threadId carries it.
    assert.ok(
      !buildReplyMime({
        from: { name: null, email: "robin@example.com" },
        to: [{ name: null, email: "grace@example.com" }],
        subject: "Re: x",
        text: "ok",
        inReplyTo: null,
      }).includes("In-Reply-To")
    );
  });

  it("only lets the named senders trigger an action item", () => {
    const msgs = parseThread(THREAD, "robin@example.com").messages;
    // [1] is the docs.google.com notification, [2] is the user's own reply.
    assert.equal(senderTriggersActionItems(msgs, "docs.google.com"), true);
    assert.equal(senderTriggersActionItems(msgs, "DOCS.GOOGLE.COM"), true);
    assert.equal(senderTriggersActionItems(msgs, "github.com"), false);
    assert.equal(senderTriggersActionItems(msgs, "github.com, docs.google.com"), true);
    // Blank ⇒ unfiltered; the user's own mail never qualifies on its own.
    assert.equal(senderTriggersActionItems(msgs, ""), true);
    assert.equal(senderTriggersActionItems(msgs, "   "), true);
    assert.equal(senderTriggersActionItems(msgs, "robin@example.com"), false);
    assert.equal(senderTriggersActionItems([], "docs.google.com"), false);
  });

  it("builds the numbered context the proposer reads, marking the user's own lines", () => {
    const ctx = buildThreadContext(parseThread(THREAD, "robin@example.com"), { numbered: true });
    assert.ok(ctx.startsWith("Subject: Q4 Ingestion Plan"));
    assert.ok(ctx.includes("[1] Grace Hopper (Google Docs) · 2025-10-09T"));
    assert.ok(ctx.includes("[2] robin@example.com (you) · "));
    assert.ok(ctx.includes("Yes, 3 retries."));
  });
});
