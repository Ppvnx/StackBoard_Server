#!/usr/bin/env node
// Regenerates golden_mime.json by running the TypeScript host's OWN lib/gmail_mime.mjs over the
// corpus below, read-only:
//
//   node internal/gmail/testdata/gen.mjs /path/to/StackBoard
//
// Every value is synthetic (example.com addresses, made-up names).
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ts = path.resolve(process.argv[2] ?? "");
const m = await import(pathToFileURL(path.join(ts, "lib/gmail_mime.mjs")).href);
const b64url = (s) => Buffer.from(s, "utf8").toString("base64url");

const DOC_HTML = `<html><head><style>body{font:12px}</style></head><body>
<table><tr><td><p>Grace Hopper mentioned you in a comment in <b>Q4 Ingestion Plan</b></p>
<blockquote>&quot;@robin can you confirm the retry budget for the CDP path?&quot;</blockquote>
<a href="https://docs.google.com/document/d/abc123/edit?disco=AAAA">Open</a>
<a href="https://docs.google.com/document/d/abc123/edit?disco=AAAA">https://docs.google.com/document/d/abc123/edit?disco=AAAA</a>
<a href="mailto:x@example.com">Mail</a><a href="https://e.example/a?x=1&amp;y=2"><img src="i.png"></a>
<ul><li>one</li><li class="x">two</li></ul>H&eacute;llo&#x1F600; &#169; caf&#233;<br/>x&nbsp;&nbsp;y
<!-- a comment <b>gone</b> --><SCRIPT>bad()</SCRIPT><Style>.x{}</style><header>kept header</header>
</td></tr></table><script>track()</script></body></html>`;

const THREAD = {
  id: "19a1b2c3d4e5f6a7",
  historyId: "4242",
  snippet: "Grace Hopper mentioned you in a comment",
  messages: [
    {
      id: "m1",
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
          { name: "cc", value: '"Hopper, Grace" <grace@example.com>, ops@example.com, not-an-address, <Bracket@Example.com>' },
          { name: "Subject", value: "Q4 Ingestion Plan - Grace Hopper mentioned you in a comment" },
        ],
        parts: [
          { mimeType: "TEXT/HTML", body: { data: b64url(DOC_HTML) } },
          { mimeType: "image/png", filename: "logo.png", body: { attachmentId: "att1", size: 100 } },
        ],
      },
    },
    {
      id: "m2",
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
              { mimeType: "text/plain", body: { data: b64url("Yes, 3 retries.\r\n").replace(/=+$/, "") } },
              { mimeType: "text/html", body: { data: b64url("<p>Yes, 3 retries.</p>") } },
            ],
          },
          { mimeType: "text/plain", filename: "notes.txt", body: { data: b64url("ATTACHED") } },
        ],
      },
    },
    {
      id: "m3",
      labelIds: ["UNREAD"],
      internalDate: "1760007200000",
      snippet: "",
      payload: {
        mimeType: "text/plain",
        headers: [
          { name: "FROM", value: '"Zoë Ünicode" <zoe@example.com>' },
          { name: "Subject", value: "" },
        ],
        body: { data: b64url("x".repeat(4100) + " 😀 tail") },
      },
    },
    { id: "m4", payload: { mimeType: "text/html", headers: [], body: { data: "" } } },
  ],
};

const EMPTY_THREAD = { id: "t-empty", snippet: "only &amp; snippet", messages: [] };

const addresses = [
  '"Ada Lovelace" <Ada@Example.com>', "ops@example.com", "not an address", "", "  <x@y.z>  ",
  "Bare Name <bare@example.com>", '""  <q@example.com>', "Ünï Cödé <u@example.com>",
];
const lists = ['"Hopper, Grace" <grace@example.com>, ops@example.com', "a@x.com,,b@x.com", "", "Name <n@x.com>, junk"];
const htmls = [DOC_HTML, "", "<p>a</p><p>b</p>\n\n\n\n<div>c</div>", '<a href="https://x.example">https://x.example</a>', '<a href="https://x.example"> </a>'];
const entityCases = ["a &amp; b &#39;c&#x27; &nbsp;d", "&bogus; &AMP; &#X41; &#1114111;", "&lt;tag&gt;"];
const subjects = ["Q4 plan", "Re: Q4 plan", "RE : x", "  ", "re:x", "Q4 — plan", "Fwd: re: x"];
const words = ["plain ascii", "line\r\nbreak", "Grâce", "  padded  ", ""];
const mimes = [
  { from: { name: "Robin Vale", email: "robin@example.com" }, to: [{ name: "Grace Hopper", email: "grace@example.com" }], subject: "Re: Q4 — plan", text: "3 retries, 30s apart — confirmed.", inReplyTo: "<abc123@docs.google.com>" },
  { from: { name: null, email: "robin@example.com" }, to: [{ name: "Hopper, Grace", email: "grace@example.com" }], subject: "Re: Q4 plan, revisited", text: "ok", inReplyTo: null },
  { from: { name: null, email: "robin@example.com" }, to: [{ name: "Grâce, Hopper", email: "grace@example.com" }, { name: 'Say "hi"', email: "s@example.com" }], subject: "x", text: "line one\nline two\r\n" + "long ".repeat(40) },
  { from: { name: null, email: "r@example.com" }, to: [{ name: null, email: "g@example.com" }], subject: "Re: x", text: "y".repeat(57), inReplyTo: "" },
];
const filters = ["docs.google.com", "DOCS.GOOGLE.COM", "github.com", "github.com, docs.google.com", "", "   ", "robin@example.com", "example.com"];

const parsed = m.parseThread(THREAD, "Robin@Example.com");
const out = {
  thread: { input: THREAD, self: "Robin@Example.com", output: parsed },
  thread_no_self: { input: THREAD, output: m.parseThread(THREAD) },
  thread_empty: { input: EMPTY_THREAD, output: m.parseThread(EMPTY_THREAD, "x@y.z") },
  addresses: addresses.map((a) => [a, m.parseAddress(a)]),
  lists: lists.map((a) => [a, m.parseAddressList(a)]),
  html: htmls.map((h) => [h, m.htmlToText(h)]),
  entities: entityCases.map((e) => [e, m.decodeEntities(e)]),
  subjects: subjects.map((s) => [s, m.replySubject(s)]),
  words: words.map((w) => [w, m.encodeHeaderWord(w)]),
  format: [
    { name: "Hopper, Grace", email: "g@x.com" }, { name: null, email: "n@x.com" }, { name: 'Say "hi"', email: "s@x.com" },
    { name: "Grâce", email: "g@x.com" }, { name: "", email: "e@x.com" },
  ].map((a) => [a, m.formatAddress(a)]),
  mime: mimes.map((x) => [x, m.buildReplyMime(x)]),
  recipients: parsed.messages.map((x) => m.replyRecipients(x)),
  context: [
    m.buildThreadContext(parsed, { numbered: true }),
    m.buildThreadContext(parsed),
    m.buildThreadContext({ subject: "", messages: [] }),
  ],
  filters: filters.map((f) => [f, m.senderTriggersActionItems(parsed.messages, f), m.senderTriggersActionItems([], f)]),
};
fs.writeFileSync(path.join(HERE, "golden_mime.json"), JSON.stringify(out, null, 1) + "\n");
