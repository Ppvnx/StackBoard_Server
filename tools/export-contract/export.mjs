#!/usr/bin/env node
/**
 * Export the TypeScript host's wire contract as JSON.
 *
 *   node tools/export-contract/export.mjs <ts-checkout> [--out <dir>]
 *
 * Writes, under <dir> (default: this repo's root):
 *
 *   schema/v2/<group>.json   one per lib/api_v2/schemas/<group>.ts, plus primitives.json (the kit's
 *                            primitives and its error shape). `$defs.<export>` is the OUTPUT shape
 *                            (what a response ships after zod's parse); `$defs.<export>.input` is the
 *                            INPUT shape (what a request body may send), present only where it differs.
 *   schema/v2/routes.json    `routes`: every "METHOD /path" under app/api/v2 (Go ServeMux wildcards) →
 *                            {body, response} refs read statically from its route({...}); `raw: true`
 *                            for a handler not built from route(). Inline schemas live in its `$defs`.
 *   contract/*.json          the host constants the client mirrors.
 *   internal/contract/testdata/zod_bodies.json
 *                            probe bodies per route body schema with zod's verdict (ok + issue paths):
 *                            the golden the Go validator is tested against.
 *
 * Read-only against the checkout: TS is loaded with its own jiti (no fs cache) and its own zod, route
 * files are PARSED (typescript's AST), never imported — importing one would open the board's database.
 */
import fs from "node:fs";
import path from "node:path";
import { createRequire, stripTypeScriptTypes } from "node:module";
import { fileURLToPath } from "node:url";

const args = process.argv.slice(2);
const outAt = args.indexOf("--out");
const OUT = outAt >= 0 ? path.resolve(args[outAt + 1]) : path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
if (outAt >= 0) args.splice(outAt, 2);
if (args.length !== 1) {
  console.error("usage: node tools/export-contract/export.mjs <ts-checkout> [--out <dir>]");
  process.exit(2);
}
const TS = path.resolve(args[0]);
const req = createRequire(path.join(TS, "package.json"));
const { createJiti } = req("jiti");
const ts = req("typescript");
const jiti = createJiti(path.join(TS, "package.json"), { fsCache: false, alias: { "@/": TS + "/" } });
const { z } = await jiti.import("zod");

const SCHEMAS_DIR = path.join(TS, "lib/api_v2/schemas");
const PRIMITIVES = path.join(TS, "lib/api_v2/primitives.ts");
const KIT = path.join(TS, "lib/api_v2/index.ts");
const errors = [];

// ── zod → JSON Schema ─────────────────────────────────────────────────────

/**
 * Output side of each `.transform()`, keyed by the transform's source. zod cannot represent a transform
 * in JSON Schema; these say what it produces. An unknown transform fails the export, never `{}`.
 */
const TRANSFORMS = {
  "(v)=>Boolean(v)": () => ({ type: "boolean" }), // primitives.bool: 0/1 → boolean
  "(s)=>s*1000": "in", // unix seconds → epoch ms: same JSON type
  "(s)=>s===null?null:s*1000": "in",
  "(v)=>v??null": "in", // nullish text → null: the input's anyOf already has null
  '(v)=>v==="1"||v==="true"': () => ({ type: "boolean" }), // query "1"/"true" → boolean
};

/**
 * `.refine()`s, keyed by the predicate's source, as the JSON Schema they mean. zod drops refinements from
 * JSON Schema silently; these keep the 400s the TS kit answers. An unknown refine fails the export.
 */
const exactlyOne = (...keys) => ({ oneOf: keys.map((k) => ({ required: [k] })) });
const REFINES = {
  "(b)=>[b.read_all,b.read_id,b.read_task_id,b.unread_id].filter((v)=>v!==undefined).length===1": exactlyOne(
    "read_all",
    "read_id",
    "read_task_id",
    "unread_id"
  ),
  "(b)=>[b.id,b.token].filter((v)=>v!==undefined).length===1": exactlyOne("id", "token"),
  "(b)=>b.title!==undefined||b.jira_key!==undefined": { anyOf: [{ required: ["title"] }, { required: ["jira_key"] }] },
  "(b)=>b.repo_id!==undefined||b.new_repo_path!==undefined": {
    anyOf: [{ required: ["repo_id"] }, { required: ["new_repo_path"] }],
  },
  '(b)=>b.type!=="external_pr"||!!b.pr_url': {
    if: { properties: { type: { const: "external_pr" } }, required: ["type"] },
    then: { required: ["pr_url"] },
  },
  '(b)=>b.type!=="decision"||!!b.question': {
    if: { properties: { type: { const: "decision" } }, required: ["type"] },
    then: { required: ["question"] },
  },
};

/** A function's source with all whitespace gone: the key the two tables above match on. */
const src = (fn) => fn.toString().replace(/\s+/g, "");
const plain = (o) => {
  const { $schema, ...rest } = o;
  return rest;
};

function toJson(schema, io) {
  return plain(
    z.toJSONSchema(schema, {
      io,
      unrepresentable: "any",
      override(ctx) {
        const def = ctx.zodSchema._zod.def;
        const js = ctx.jsonSchema;
        if (UNREPRESENTABLE.has(def.type)) throw new Error(`z.${def.type}() has no JSON Schema`);
        if (def.type === "pipe" && def.out._zod.def.type === "transform" && io === "output") {
          const key = src(def.out._zod.def.transform);
          const how = TRANSFORMS[key];
          if (!how) throw new Error(`unmapped .transform(): ${key} — add its output shape to TRANSFORMS`);
          for (const k of Object.keys(js)) delete js[k];
          Object.assign(js, how === "in" ? plain(z.toJSONSchema(def.in, { io: "input" })) : how());
        }
        // zod reports a discriminated union's issues at the discriminator, or inside the branch it names;
        // say which property that is so a validator can do the same.
        if (def.type === "union" && def.discriminator) js["x-discriminator"] = def.discriminator;
        for (const check of def.checks ?? []) {
          const c = check._zod.def;
          if (c.check === "custom") {
            const key = src(c.fn);
            const frag = REFINES[key];
            if (!frag) throw new Error(`unmapped .refine(): ${key} — add its JSON Schema to REFINES`);
            (js.allOf ??= []).push(frag);
          }
          // .trim() rewrites the value the handler sees; JSON Schema can only say so. A trimmed
          // min(1) string must hold a non-blank character, which a pattern CAN check.
          // ponytail: maxLength still counts the padding zod trims off; a regex could fix that edge.
          if (c.check === "overwrite") {
            js["x-trim"] = true;
            if (js.minLength === 1 && !js.pattern) js.pattern = "\\S";
          }
        }
      },
    })
  );
}

const UNREPRESENTABLE = new Set(["custom", "date", "function", "bigint", "symbol", "map", "set", "nan", "promise", "undefined", "void"]);
const isZod = (v) => v && typeof v === "object" && "_zod" in v;

/** One group file: every zod export, output side, plus `.input` where the input side differs. */
function groupDoc(mod, only) {
  const defs = {};
  for (const [name, value] of Object.entries(mod)) {
    if (!isZod(value) || (only && !only.includes(name))) continue;
    try {
      const out = toJson(value, "output");
      const inp = toJson(value, "input");
      defs[name] = out;
      if (JSON.stringify(inp) !== JSON.stringify(out)) defs[`${name}.input`] = inp;
    } catch (e) {
      errors.push(`${name}: ${e.message}`);
    }
  }
  return defs;
}

const schemaDoc = (defs) => ({ $schema: "https://json-schema.org/draft/2020-12/schema", $defs: defs });

// Group of each loaded module, for resolving route imports to refs.
const groupOfFile = new Map();
const groupDefs = {};

const groupFiles = fs
  .readdirSync(SCHEMAS_DIR)
  .filter((f) => f.endsWith(".ts"))
  .sort();
for (const f of groupFiles) {
  const file = path.join(SCHEMAS_DIR, f);
  const group = f.replace(/\.ts$/, "");
  groupOfFile.set(file, group);
  groupDefs[group] = groupDoc(await jiti.import(file));
}
groupOfFile.set(PRIMITIVES, "primitives");
groupOfFile.set(KIT, "primitives");
groupDefs.primitives = {
  ...groupDoc(await jiti.import(PRIMITIVES)),
  ...groupDoc(await jiti.import(KIT), ["errorCode", "errorSchema"]),
};

// ── routes, read statically ───────────────────────────────────────────────

const METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD"];
const V2 = path.join(TS, "app/api/v2");
const sources = new Map();

function sourceOf(file) {
  if (!sources.has(file)) {
    const sf = ts.createSourceFile(file, fs.readFileSync(file, "utf8"), ts.ScriptTarget.Latest, true);
    const imports = new Map();
    const locals = new Map();
    for (const st of sf.statements) {
      if (ts.isImportDeclaration(st) && st.importClause && !st.importClause.isTypeOnly) {
        const from = st.moduleSpecifier.text;
        const nb = st.importClause.namedBindings;
        if (nb && ts.isNamedImports(nb)) {
          for (const el of nb.elements) {
            if (!el.isTypeOnly) imports.set(el.name.text, { from, name: (el.propertyName ?? el.name).text });
          }
        }
      } else if (ts.isVariableStatement(st)) {
        for (const d of st.declarationList.declarations) if (ts.isIdentifier(d.name)) locals.set(d.name.text, d);
      } else if (ts.isFunctionDeclaration(st) && st.name) {
        locals.set(st.name.text, st);
      }
    }
    sources.set(file, { file, sf, imports, locals });
  }
  return sources.get(file);
}

function resolveModule(from, fromFile) {
  if (from === "zod") return "zod";
  const base = from.startsWith("@/") ? path.join(TS, from.slice(2)) : from.startsWith(".") ? path.resolve(path.dirname(fromFile), from) : null;
  if (!base) return null;
  for (const c of [base, `${base}.ts`, `${base}.mjs`, path.join(base, "index.ts")]) {
    if (fs.existsSync(c) && fs.statSync(c).isFile()) return c;
  }
  return null;
}

/** Modules safe to IMPORT (pure, no host state): zod, the schema groups, the kit, the column constants. */
const importable = (file) => file === "zod" || groupOfFile.has(file) || file === path.join(TS, "lib/columns.ts");

/** Where `name` comes from in `ctx`: {file, export} for an importable module, {ctx, decl} for a parsed one. */
function lookup(ctx, name) {
  const imp = ctx.imports.get(name);
  if (imp) {
    const file = resolveModule(imp.from, ctx.file);
    if (!file) return null;
    if (importable(file)) return { file, export: imp.name };
    const other = sourceOf(file);
    const decl = other.locals.get(imp.name);
    return decl ? { ctx: other, decl } : null;
  }
  const decl = ctx.locals.get(name);
  return decl ? { ctx, decl } : null;
}

const valueCache = new Map();
async function valueOf(ctx, name) {
  const at = lookup(ctx, name);
  if (!at) return undefined;
  if (at.file) return at.file === "zod" ? (await jiti.import("zod"))[at.export] : (await jiti.import(at.file))[at.export];
  const key = `${at.ctx.file}#${name}`;
  if (!valueCache.has(key)) {
    if (!ts.isVariableDeclaration(at.decl) || !at.decl.initializer) throw new Error(`${name} is not a const`);
    valueCache.set(key, await evaluate(at.ctx, at.decl.initializer));
  }
  return valueCache.get(key);
}

/** Evaluate a (pure zod) expression from a parsed file, binding the names it references. */
async function evaluate(ctx, node) {
  const names = new Set();
  const visit = (n) => {
    if (ts.isIdentifier(n)) {
      const p = n.parent;
      const isKey = (ts.isPropertyAccessExpression(p) && p.name === n) || (ts.isPropertyAssignment(p) && p.name === n);
      if (!isKey && (ctx.imports.has(n.text) || ctx.locals.has(n.text))) names.add(n.text);
    }
    ts.forEachChild(n, visit);
  };
  visit(node);
  const bound = [...names];
  const values = [];
  for (const n of bound) values.push(await valueOf(ctx, n));
  const js = stripTypeScriptTypes(`(${node.getText(ctx.sf)})`);
  return new Function(...bound, `return ${js};`)(...values);
}

/** The {body, response} refs (or inline schemas) of a route({...}) call. */
async function specOf(ctx, call, routeKey, inline) {
  const obj = call.arguments[0];
  if (!obj || !ts.isObjectLiteralExpression(obj)) throw new Error("route() without an object literal");
  const out = {};
  for (const kind of ["body", "response"]) {
    const prop = obj.properties.find((p) => p.name && p.name.getText(ctx.sf) === kind);
    if (!prop) {
      out[kind] = null;
      continue;
    }
    const expr = ts.isShorthandPropertyAssignment(prop) ? prop.name : prop.initializer;
    const io = kind === "body" ? "input" : "output";
    const schema = await evaluate(ctx, expr);
    if (!isZod(schema)) throw new Error(`${kind} is not a zod schema`);
    const at = ts.isIdentifier(expr) ? lookup(ctx, expr.text) : null;
    const group = at?.file && groupOfFile.get(at.file);
    if (group) {
      const defs = groupDefs[group];
      if (!(at.export in defs)) throw new Error(`${expr.text} is not an exported schema of ${group}`);
      out[kind] = `${group}.json#/$defs/${io === "input" && `${at.export}.input` in defs ? `${at.export}.input` : at.export}`;
    } else {
      const key = `${routeKey.replace(/[{}.]/g, "").replace(/[ /]+/g, "_")}.${kind}`;
      if (key in inline) throw new Error(`inline key collision: ${key}`);
      inline[key] = toJson(schema, io);
      out[kind] = `routes.json#/$defs/${key}`;
    }
    if (kind === "body") bodyCases[out[kind]] ??= casesFor(schema, toJson(schema, "input"));
  }
  return out;
}

// ── zod's own verdicts, the golden the Go validator is tested against ─────

const bodyCases = {};
const PROBES = [null, "  ", "x", 1.5, 0, 1, true, [], {}];

/** Probe bodies for one body schema, each with zod's verdict: ok, and the issue paths it reports. */
function casesFor(schema, json) {
  const bodies = [{}, [], "x"];
  for (const p of Object.keys(json.properties ?? {})) for (const v of PROBES) bodies.push({ [p]: v });
  const d = json["x-discriminator"];
  for (const branch of d ? json.oneOf : []) {
    const tag = { [d]: branch.properties[d].const };
    bodies.push(tag);
    for (const p of Object.keys(branch.properties)) if (p !== d) for (const v of PROBES) bodies.push({ ...tag, [p]: v });
  }
  return bodies.map((body) => {
    const r = schema.safeParse(body);
    return { body, ok: r.success, paths: r.success ? [] : [...new Set(r.error.issues.map((i) => i.path.map(String).join(".")))].sort() };
  });
}

const isRouteCall = (n) => ts.isCallExpression(n) && ts.isIdentifier(n.expression) && n.expression.text === "route";

/** The first route(...) call inside `node`, following names into helpers under app/api/v2 (shared.ts). */
function findRouteCall(ctx, node, seen = new Set()) {
  let found = null;
  const visit = (n) => {
    if (found) return;
    if (isRouteCall(n)) {
      found = { ctx, call: n };
      return;
    }
    if (ts.isIdentifier(n) && !seen.has(`${ctx.file}#${n.text}`)) {
      const at = lookup(ctx, n.text);
      if (at?.decl && at.ctx.file.startsWith(V2 + path.sep)) {
        seen.add(`${ctx.file}#${n.text}`);
        const r = findRouteCall(at.ctx, at.decl, seen);
        if (r) {
          found = r;
          return;
        }
      }
    }
    ts.forEachChild(n, visit);
  };
  visit(node);
  return found;
}

function walk(dir) {
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((e) => {
    const p = path.join(dir, e.name);
    return e.isDirectory() ? walk(p) : e.name === "route.ts" ? [p] : [];
  });
}

/** app/api/v2/a/[id]/[...rest]/route.ts → /api/v2/a/{id}/{rest...} */
const urlOf = (file) =>
  "/" +
  path
    .relative(path.join(TS, "app"), path.dirname(file))
    .split(path.sep)
    .filter((s) => !/^\(.*\)$/.test(s))
    .map((s) => s.replace(/^\[\.\.\.(.+)\]$/, "{$1...}").replace(/^\[(.+)\]$/, "{$1}"))
    .join("/");

const routes = {};
const inline = {};
for (const file of walk(V2).sort()) {
  const ctx = sourceOf(file);
  const url = urlOf(file);
  const exported = new Map(); // method → declaration node
  for (const st of ctx.sf.statements) {
    const isExport = st.modifiers?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
    if (ts.isVariableStatement(st) && isExport) {
      for (const d of st.declarationList.declarations) if (METHODS.includes(d.name.text)) exported.set(d.name.text, d.initializer);
    } else if (ts.isFunctionDeclaration(st) && isExport && st.name && METHODS.includes(st.name.text)) {
      exported.set(st.name.text, st);
    } else if (ts.isExportDeclaration(st) && st.exportClause && ts.isNamedExports(st.exportClause)) {
      for (const el of st.exportClause.elements) {
        if (METHODS.includes(el.name.text)) exported.set(el.name.text, ctx.locals.get((el.propertyName ?? el.name).text));
      }
    }
  }
  for (const method of METHODS) {
    if (!exported.has(method)) continue;
    const key = `${method} ${url}`;
    const node = exported.get(method);
    try {
      // A function declaration is a hand-written handler (SSE, bytes, CORS preflight, passthrough).
      const found = node && !ts.isFunctionDeclaration(node) ? findRouteCall(ctx, node) : null;
      routes[key] = found ? await specOf(found.ctx, found.call, key, inline) : { body: null, response: null, raw: true };
    } catch (e) {
      errors.push(`${key}: ${e.message}`);
    }
  }
}

// ── host constants the client mirrors ─────────────────────────────────────

/** Every non-function export (in export-name order, as a module namespace lists them), Sets as arrays. */
function data(mod, only) {
  const out = {};
  for (const [k, v] of Object.entries(mod)) {
    if (typeof v === "function" || (only && !only.includes(k))) continue;
    out[k] = v;
  }
  return JSON.parse(JSON.stringify(out, (_, v) => (v instanceof Set ? [...v] : v instanceof Map ? Object.fromEntries(v) : v)));
}

const agents = await jiti.import(path.join(TS, "lib/agents.ts"));
const contract = {
  columns: data(await jiti.import(path.join(TS, "lib/columns.ts"))),
  theme: data(await jiti.import(path.join(TS, "lib/theme.ts"))),
  // The host's own nav vocabulary: the placement VALUES it validates. Page ids are the client's
  // (lib/navItems.ts went with the React UI; settings stores nav ids without interpreting them).
  nav: data(await jiti.import(path.join(TS, "lib/nav_placement.mjs"))),
  slack_emoji: data(await jiti.import(path.join(TS, "lib/slackEmoji.ts"))),
  agents: {
    builtin_agents: agents.builtinAgents(),
    ...data(agents, ["LOCKED_AGENT_FIELDS", "LAUNCHER_ROLES"]),
  },
};

if (errors.length) {
  console.error(`export failed:\n  ${errors.join("\n  ")}`);
  process.exit(1);
}

// ── write ─────────────────────────────────────────────────────────────────

const write = (rel, value) => {
  const file = path.join(OUT, rel);
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, JSON.stringify(value, null, 2) + "\n");
};
const schemaDir = path.join(OUT, "schema/v2");
if (fs.existsSync(schemaDir)) for (const f of fs.readdirSync(schemaDir)) if (f.endsWith(".json")) fs.rmSync(path.join(schemaDir, f));
for (const [group, defs] of Object.entries(groupDefs)) write(`schema/v2/${group}.json`, schemaDoc(defs));
write("schema/v2/routes.json", { ...schemaDoc(inline), routes });
write("internal/contract/testdata/zod_bodies.json", bodyCases);
for (const [name, value] of Object.entries(contract)) write(`contract/${name}.json`, value);
console.log(
  `wrote ${Object.keys(groupDefs).length} schema groups, ${Object.keys(routes).length} routes (${Object.keys(inline).length} inline schemas), ${Object.keys(contract).length} contract files to ${OUT}`
);
