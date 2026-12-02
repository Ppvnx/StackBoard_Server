// The StackBoard extension runner: ONE installed extension, out of the host's process.
//
// The Go host spawns `node runner.mjs` per active extension and speaks newline-delimited JSON-RPC 2.0
// over stdin/stdout, both ways, strictly ordered on one channel (a settings push sent before a call is
// seen before it). This file rebuilds the `host` object lib/extensions.ts handed `register(host)`
// in-process, so an extension written for the TypeScript host runs unchanged:
//
//   - REGISTRATIONS (page, route, tool, job, check, slot, cards, outbound, alerts, preset, …) are kept
//     here and announced to the host as `reg` notifications; the host calls back `call.*`.
//   - SYNCHRONOUS reads (config(), settings()) read a mirror the host pushes after every settings
//     change; host.db is this process's own SQLite handle on the board's database (WAL).
//   - Writes the host owns (notify, badge, setConfig, …) are notifications, processed by the host in
//     order — before the reply of the call that made them.
//
// stdout is the protocol: console.* and process.stdout.write go to stderr, which the host logs as
// `[ext:<id>] …`.
import { createInterface } from "node:readline";
import { resolve, sep } from "node:path";
import { pathToFileURL } from "node:url";
import { format } from "node:util";

const protocolWrite = process.stdout.write.bind(process.stdout);
process.stdout.write = (chunk, ...rest) => process.stderr.write(chunk, ...rest);
for (const level of ["log", "info", "debug", "warn", "error", "trace"]) {
  console[level] = (...args) => process.stderr.write(format(...args) + "\n");
}

const send = (msg) => protocolWrite(JSON.stringify({ jsonrpc: "2.0", ...msg }) + "\n");
const notify = (method, params = {}) => send({ method, params });

let nextId = 1;
const waiting = new Map();
/** A request TO the host; resolves with its result, rejects with its error. */
function request(method, params) {
  const id = nextId++;
  send({ id, method, params });
  return new Promise((ok, fail) => waiting.set(id, { ok, fail }));
}

const ID_RE = /^[a-z][a-z0-9_-]{0,63}$/;
const HTTP_CODES = ["invalid_request", "not_found", "conflict"];

/** host.httpError: the error a route/tool/onConfig throws to answer in the v2 shape. */
class ExtensionHttpError extends Error {
  constructor(code, message) {
    super(message);
    this.name = "ExtensionHttpError";
    this.code = code;
  }
}
/** An error as the host reads it: a typed v2 code when the extension threw httpError. */
function wireError(err, stack = false) {
  const message = err instanceof Error ? (stack ? (err.stack ?? err.message) : err.message) : String(err);
  const type = err && HTTP_CODES.includes(err.code) && (err instanceof ExtensionHttpError || err.name === "ExtensionHttpError" || err.name === "ApiError") ? err.code : undefined;
  return { code: -32000, message, ...(type ? { data: { type } } : {}) };
}

// ── host.db: better-sqlite3's surface over node:sqlite ──────────────────────
// ponytail: the common better-sqlite3 calls (exec, prepare → run/get/all/iterate/pluck, pragma,
// transaction, close); add one here when an extension needs it.
async function openDb(path) {
  const { DatabaseSync } = await import("node:sqlite");
  const raw = new DatabaseSync(path);
  raw.exec("PRAGMA busy_timeout = 5000");
  raw.exec("PRAGMA journal_mode = WAL");
  const plain = (row) => (row && typeof row === "object" ? { ...row } : row);
  const statement = (sql) => {
    const st = raw.prepare(sql);
    let pluck = false;
    const shape = (row) => (row === undefined ? undefined : pluck ? Object.values(row)[0] : plain(row));
    const args = (a) => (a.length === 1 && Array.isArray(a[0]) ? a[0] : a);
    const s = {
      run: (...a) => {
        const r = st.run(...args(a));
        return { changes: Number(r.changes), lastInsertRowid: r.lastInsertRowid };
      },
      get: (...a) => shape(st.get(...args(a))),
      all: (...a) => st.all(...args(a)).map(shape),
      iterate: function* (...a) {
        for (const row of st.all(...args(a))) yield shape(row);
      },
      pluck: (on = true) => {
        pluck = on;
        return s;
      },
      source: sql,
    };
    return s;
  };
  let depth = 0;
  return {
    exec: (sql) => {
      raw.exec(sql);
    },
    prepare: statement,
    pragma: (text, opts = {}) => {
      const rows = raw.prepare(`PRAGMA ${text}`).all().map(plain);
      return opts.simple ? (rows[0] ? Object.values(rows[0])[0] : undefined) : rows;
    },
    transaction: (fn) => (...a) => {
      const sp = `sb_tx_${depth}`;
      raw.exec(depth === 0 ? "BEGIN" : `SAVEPOINT ${sp}`);
      depth++;
      try {
        const out = fn(...a);
        depth--;
        raw.exec(depth === 0 ? "COMMIT" : `RELEASE ${sp}`);
        return out;
      } catch (err) {
        depth--;
        raw.exec(depth === 0 ? "ROLLBACK" : `ROLLBACK TO ${sp}; RELEASE ${sp}`);
        throw err;
      }
    },
    close: () => raw.close(),
    get open() {
      return raw.isOpen ?? true;
    },
    name: path,
  };
}

// ── what the extension registered ──────────────────────────────────────────
const reg = {
  pages: new Map(),
  routes: new Map(),
  tools: new Map(),
  checks: new Map(),
  slots: new Map(),
  jobs: new Map(),
  cards: null,
  outbound: null,
  onAcceptReply: null,
  alerts: null,
  onDisable: null,
  onConfig: null,
  mcpServer: null,
  cleanup: null,
};
const listeners = new Map(); // event name ("*" = every event) → Set of fns
let settings = {};
let ext = { id: "", dir: "", apiBase: "" };
/** A running onDisable: the process outlives the unload until it settles. */
let disabling = null;

function listen(name, fn) {
  let set = listeners.get(name);
  if (!set) {
    listeners.set(name, (set = new Set()));
    notify("subscribe", { name });
  }
  set.add(fn);
  return () => {
    if (!set.delete(fn) || set.size > 0) return;
    listeners.delete(name);
    notify("unsubscribe", { name });
  };
}

const ownConfig = () => settings?.extensions?.config?.[ext.id] ?? {};

function makeHost(db) {
  const id = ext.id;
  return {
    id,
    dir: ext.dir,
    log: (msg) => process.stderr.write(`${msg}\n`),
    config: ownConfig,
    setConfig: (patch) => {
      const prev = { ...ownConfig() };
      const next = { ...prev };
      for (const [k, v] of Object.entries(patch ?? {})) {
        if (v === null) delete next[k];
        else next[k] = v;
      }
      reg.onConfig?.(next, prev); // the extension's own say runs for its own writes too
      settings = { ...settings, extensions: { ...(settings.extensions ?? {}), config: { ...(settings.extensions?.config ?? {}), [id]: next } } };
      notify("setConfig", { patch });
    },
    settings: () => settings,
    db,
    events: {
      on: (event, fn) => listen(event, (_name, payload) => fn(payload)),
      onAny: (fn) => listen("*", fn),
    },
    changed: () => notify("changed"),
    job: (spec) => {
      if (!ID_RE.test(spec.id)) throw new Error(`job id ${JSON.stringify(spec.id)} must match ${ID_RE}`);
      reg.jobs.set(spec.id, spec);
      notify("reg", { kind: "job", id: spec.id, name: spec.name, schedule: spec.schedule });
    },
    route: (method, path, fn) => {
      const key = `${method} ${String(path).replace(/^\/+/, "")}`;
      reg.routes.set(key, fn);
      notify("reg", { kind: "route", key });
    },
    page: (pageId, render) => {
      reg.pages.set(pageId, render);
      notify("reg", { kind: "page", id: pageId });
    },
    tool: (tool) => {
      reg.tools.set(tool.name, tool);
      notify("reg", { kind: "tool", name: tool.name, description: tool.description, input: tool.input ?? {} });
    },
    check: (probe) => {
      reg.checks.set(probe.id, probe);
      notify("reg", { kind: "check", id: probe.id, label: probe.label });
    },
    notify: ({ title, type = "action_items", taskId = null, once, fix }) => {
      notify("notify", { title, type, taskId, once, fix });
    },
    clearNotify: (type, once) => notify("clearNotify", { type, once }),
    api: async (path, init) => {
      const res = await fetch(`${ext.apiBase}${path}`, {
        ...init,
        headers: { "content-type": "application/json", ...(init?.headers ?? {}) },
      });
      const text = await res.text();
      let body = text;
      try {
        body = JSON.parse(text);
      } catch {
        // not JSON
      }
      if (!res.ok) throw new Error(`${init?.method ?? "GET"} ${path} → ${res.status}: ${text.slice(0, 300)}`);
      return body;
    },
    httpError: (code, message) => new ExtensionHttpError(code, message),
    slot: (slot, render) => {
      reg.slots.set(slot, render);
      notify("reg", { kind: "slot", slot });
    },
    cards: (render) => {
      reg.cards = render;
      notify("reg", { kind: "cards" });
    },
    badge: (pageId, count) => notify("badge", { pageId, count }),
    outbound: (buffer) => {
      reg.outbound = buffer;
      notify("reg", { kind: "outbound" });
    },
    proposeActionItems: ({ ref, link = null, items }) => request("proposeActionItems", { ref, link, items }),
    onAcceptReply: (fn) => {
      reg.onAcceptReply = fn;
      notify("reg", { kind: "onAcceptReply" });
    },
    alerts: (list) => {
      reg.alerts = list;
      notify("reg", { kind: "alerts" });
    },
    oneshot: (input) => request("oneshot", input),
    preset: (preset) => notify("reg", { kind: "preset", preset }),
    onDisable: (fn) => {
      reg.onDisable = fn;
      notify("reg", { kind: "onDisable" });
    },
    onConfig: (fn) => {
      reg.onConfig = fn;
      notify("reg", { kind: "onConfig" });
    },
    mcpServer: (fn) => {
      reg.mcpServer = fn;
      notify("reg", { kind: "mcpServer" });
    },
  };
}

// ── the host's calls ───────────────────────────────────────────────────────
const handlers = {
  async init({ id, dir, main, apiBase, dbPath, settings: s }) {
    ext = { id, dir, apiBase };
    settings = s ?? {};
    const entry = resolve(dir, main);
    if (!entry.startsWith(dir + sep)) throw new Error("main escapes the extension directory");
    const mod = await import(pathToFileURL(entry).href);
    const register = mod.register ?? mod.default;
    if (typeof register !== "function") throw new Error(`${main} must export register(host)`);
    const ret = await register(makeHost(await openDb(dbPath)));
    if (typeof ret === "function") reg.cleanup = ret;
    return { ok: true };
  },
  async unload() {
    try {
      await reg.cleanup?.();
    } catch (err) {
      console.warn("deactivate threw:", err);
    }
    return { ok: true };
  },
  "call.page": async ({ pageId, query }) => reg.pages.get(pageId)({ query }),
  "call.route": async ({ method, path, query, body }) => {
    const fn = reg.routes.get(`${method} ${path}`);
    if (!fn) throw new ExtensionHttpError("not_found", `${method} ${ext.id}/routes/${path}`);
    return (await fn({ method, path, query, body })) ?? null;
  },
  "call.tool": async ({ name, input, ctx }) => {
    const tool = reg.tools.get(name);
    if (!tool) throw new ExtensionHttpError("not_found", `tool ${ext.id}/${name}`);
    try {
      return { content: String(await tool.handler(input ?? {}, ctx)), is_error: false };
    } catch (err) {
      return { content: err instanceof Error ? err.message : String(err), is_error: true };
    }
  },
  "call.check": async ({ id }) => {
    try {
      return await reg.checks.get(id).run();
    } catch (err) {
      return { ok: false, detail: err instanceof Error ? err.message : String(err) };
    }
  },
  "call.slot": async ({ slot, ctx }) => reg.slots.get(slot)(ctx),
  "call.cards": async ({ taskIds }) => (await reg.cards(taskIds)) ?? {},
  "call.outbound.list": async () => reg.outbound.list(),
  "call.outbound.approve": async ({ id }) => {
    await reg.outbound.approve(id);
    return null;
  },
  "call.outbound.cancel": async ({ id }) => {
    await reg.outbound.cancel(id);
    return null;
  },
  "call.acceptReply": async ({ item }) => reg.onAcceptReply(item) ?? null,
  "call.alerts": async () => reg.alerts(),
  "call.job": async ({ id, run }) => {
    await reg.jobs.get(id).run((msg) => notify("job.log", { run, msg: String(msg) }));
    return null;
  },
  "call.disable": async () => {
    // Not awaited by the host: an uninstall can take a minute. The unload that follows waits for it.
    disabling = Promise.resolve()
      .then(() => reg.onDisable?.())
      .catch((err) => console.warn("onDisable threw:", err));
    return null;
  },
  "call.configWillChange": async ({ next, prev }) => {
    reg.onConfig?.(next, prev);
    return null;
  },
  "call.mcpServer": async ({ harness }) => reg.mcpServer?.({ harness }) ?? null,
};

const notifications = {
  settings: (s) => {
    settings = s ?? {};
  },
  event: ({ name, payload }) => {
    for (const key of [name, "*"]) {
      for (const fn of listeners.get(key) ?? []) {
        try {
          fn(name, payload);
        } catch (err) {
          console.warn(`listener for ${name} threw:`, err);
        }
      }
    }
  },
};

const rl = createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  if (!line.trim()) return;
  let msg;
  try {
    msg = JSON.parse(line);
  } catch {
    console.warn("runner: unreadable message from the host");
    return;
  }
  if (!msg.method) {
    const w = waiting.get(msg.id);
    if (!w) return;
    waiting.delete(msg.id);
    if (msg.error) w.fail(Object.assign(new Error(msg.error.message), msg.error.data?.type ? { code: msg.error.data.type } : {}));
    else w.ok(msg.result ?? null);
    return;
  }
  if (msg.id === undefined || msg.id === null) {
    notifications[msg.method]?.(msg.params);
    return;
  }
  const fn = handlers[msg.method];
  Promise.resolve()
    .then(() => {
      if (!fn) throw new Error(`unknown method ${msg.method}`);
      return fn(msg.params ?? {});
    })
    .then(
      (result) => send({ id: msg.id, result: result === undefined ? null : result }),
      (err) => send({ id: msg.id, error: wireError(err, msg.method === "init") })
    )
    .finally(() => {
      if (msg.method === "unload") Promise.resolve(disabling).finally(() => setImmediate(() => process.exit(0)));
    });
});
rl.on("close", () => process.exit(0));
process.on("unhandledRejection", (err) => console.warn("unhandled rejection:", err));
