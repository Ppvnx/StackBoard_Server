#!/usr/bin/env node
// Regenerates golden_snapshot_json.json: what lib/poller.ts writePrSnapshot stores in
// pr_snapshot.reviews_json / comments_json / labels_json for a corpus of tricky values. The poller
// builds those arrays from the GraphQL payload and JSON.stringify's them; the TS and Go writers must
// produce the same bytes or every row flap-rewrites during the strangler.
//
//   node internal/github/testdata/gen/snapshot.mjs
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const TEXTS = [
  "plain", "", "<b>&amp;</b> \"quoted\" \\ back", "line\nbreak\r\ttab\b\f", "\u0001\u001f\u007f",
  "emoji 🤖 and CJK 漢字", "sep par ", "zwj‍ nbsp ", "a/b", "@user ```suggestion\nx\n```",
];

// As the poller flattens them: author {login, __typename} (or null), then the fields in order.
const actor = (login, type) => (login ? (type === undefined ? { login } : { login, __typename: type }) : null);
const reviews = TEXTS.map((t, i) => ({
  author: actor(i % 3 ? `user${i}` : "", i % 2 ? "User" : "Bot"),
  state: i % 4 ? "COMMENTED" : null,
  body: t,
  submittedAt: i % 5 ? `2026-10-0${(i % 9) + 1}T10:00:00Z` : null,
}));
const comments = TEXTS.map((t, i) => ({
  author: actor(`c${i}`, i % 2 ? "User" : undefined),
  body: i % 4 ? t : null,
  createdAt: "2026-10-22T10:00:00Z",
}));
const labels = TEXTS.map((t, i) => ({ name: t || "x", color: i % 2 ? "ededed" : null }));

const cases = [
  { kind: "reviews", value: reviews, json: JSON.stringify(reviews) },
  { kind: "comments", value: comments, json: JSON.stringify(comments) },
  { kind: "labels", value: labels, json: JSON.stringify(labels) },
  { kind: "reviews", value: [], json: JSON.stringify([]) },
];
fs.writeFileSync(path.join(HERE, "..", "golden_snapshot_json.json"), JSON.stringify(cases, null, 1) + "\n");
