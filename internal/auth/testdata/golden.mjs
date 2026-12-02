// Regenerates the auth goldens from the TypeScript host's lib/host_auth.mjs — the oracle the Go port
// is checked against. Usage: node golden.mjs <path to the TS checkout> <this testdata dir>
//   tokens.json           a token file in the TS writer's exact format, for two fixture plaintexts
//   tokens.revoked.json   that file after the TS revokeToken(<first id>) rewrote it
//   gate.json             allowRequest's decision and clientAddress over a table of requests:
//                         [method, url, peer, authorization|null, x-stackboard-remote|null, allow, client]
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const [ts, out] = process.argv.slice(2);
const auth = await import(pathToFileURL(path.join(ts, "lib/host_auth.mjs")).href);

const PLAIN = { aaaa0001: "sbt_fixture-token-a", bbbb0002: "sbt_fixture-token-b" };
const hash = (t) => crypto.createHash("sha256").update(t).digest("hex");
const tokens = [
  { id: "aaaa0001", name: "Phone (192.0.2.10)", hash: hash(PLAIN.aaaa0001), created_at: 1700000000000 },
  { id: "bbbb0002", name: "héadless — «test» <&>", hash: hash(PLAIN.bbbb0002), created_at: 1700000000001 },
];
const file = path.join(out, "tokens.json");
fs.writeFileSync(file, `${JSON.stringify({ tokens }, null, 2)}\n`); // writeTokens' expression
const revoked = path.join(out, "tokens.revoked.json");
fs.copyFileSync(file, revoked);
if (!auth.revokeToken("aaaa0001", revoked)) throw new Error("revoke failed");
if (!auth.verifyToken(PLAIN.bbbb0002, file) || auth.verifyToken(PLAIN.aaaa0001, revoked)) throw new Error("verify");

const LAN = "192.0.2.10"; // TEST-NET-1: never this machine
const rows = [];
const add = (method, url, peer, authorization, remote) => {
  const headers = {};
  if (authorization !== null) headers.authorization = authorization;
  if (remote !== null) headers["x-stackboard-remote"] = remote;
  const req = { method, url, headers, socket: { remoteAddress: peer } };
  rows.push([method, url, peer, authorization, remote, auth.allowRequest(req, file), auth.clientAddress(req)]);
};
const targets = [
  ["GET", "/api/v2/auth/hello"], ["HEAD", "/api/v2/auth/hello"], ["POST", "/api/v2/auth/hello"],
  ["GET", "/api/v2/auth/hello?x=1"], ["GET", "/api/v2/auth/hello/"], ["GET", "//api/v2/auth/hello"],
  ["GET", "/api/v2/auth/hello/../tokens"], ["GET", "/api/v2/auth/../auth/hello"],
  ["POST", "/api/v2/auth/requests"], ["GET", "/api/v2/auth/requests"], ["POST", "/api/v2/auth/requests/abc"],
  ["GET", "/api/v2/auth/requests/abc_DEF-1?secret=x"], ["GET", "/api/v2/auth/requests/abc/def"],
  ["GET", "/api/v2/auth/requests/a%2Fb"], ["GET", "/api/v2/auth/requests/..%2Ftokens"],
  ["GET", "/api/lan-https/cert"], ["GET", "/api/lan-https/cert.pem"], ["GET", "/api/v2/tasks"],
  ["GET", "/api/runs/1/ws"], ["GET", "http://host/api/v2/auth/hello"],
];
for (const peer of ["127.0.0.1", "::1", "::ffff:127.0.0.1", "127.9.9.9", LAN, `::ffff:${LAN}`])
  for (const [method, url] of targets) for (const remote of [null, LAN, "127.0.0.1"]) add(method, url, peer, null, remote);
const auths = [
  `Bearer ${PLAIN.aaaa0001}`, `Bearer   ${PLAIN.bbbb0002}  `, `bearer ${PLAIN.aaaa0001}`, "Bearer sbt_nope",
  "Bearer ", `Basic ${PLAIN.aaaa0001}`, PLAIN.aaaa0001,
];
for (const peer of ["127.0.0.1", LAN, `::ffff:${LAN}`])
  for (const authorization of auths)
    for (const url of ["/api/v2/tasks", "/api/v2/auth/requests"]) for (const remote of [null, LAN]) add("GET", url, peer, authorization, remote);
fs.writeFileSync(path.join(out, "gate.json"), `[\n${rows.map((r) => JSON.stringify(r)).join(",\n")}\n]\n`);
