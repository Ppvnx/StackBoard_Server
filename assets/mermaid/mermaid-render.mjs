#!/usr/bin/env node
/**
 * Mermaid source → SVG, in a process of its own.
 *
 * WHY A SEPARATE PROCESS. Mermaid is a browser library: it reads `document`,
 * `window` and `CSSStyleSheet` as GLOBALS, so rendering in-process would mean
 * assigning them onto next-server's `globalThis`. React and Next decide server
 * vs. browser with `typeof window === "undefined"`, so that assignment would
 * quietly convince the server it is a browser. A child process gets its own
 * global scope, and as a plain `.mjs` spawned by path it never passes through
 * Turbopack either — which is why neither `jsdom` nor `mermaid` needs a
 * `serverExternalPackages` entry. Same shape as scripts/pty-daemon.mjs.
 *
 * WHY JSDOM AND NOT `@mermaid-js/mermaid-cli`. That package is the obvious fit
 * but it renders through puppeteer, which downloads a ~170MB Chromium on every
 * install and update of a localhost kanban board. The PRD allows "a lighter DOM
 * shim ... but writing a Mermaid renderer is not" — jsdom plus the geometry
 * below is that shim: mermaid still does every bit of the parsing, layout and
 * drawing.
 *
 * Protocol: `{"source": "..."}` on stdin, `{"ok":true,"svg":"..."}` or
 * `{"ok":false,"kind":"source"|"renderer","message":"..."}` on stdout. `kind`
 * is the difference between "your diagram is invalid" (400, message forwarded)
 * and "this renderer broke" (500, message logged and never forwarded). Always
 * exits 0 when it produced an answer either way; a non-zero exit means it fell
 * over before it could answer at all.
 *
 * stdout is RESERVED for that one JSON line — mermaid logs through `console`,
 * so console is rebound to stderr before it is imported.
 */
import { JSDOM } from "jsdom";

for (const level of ["log", "info", "warn", "debug", "trace"]) {
  console[level] = (...args) => process.stderr.write(`${args.join(" ")}\n`);
}

// ── the geometry jsdom does not implement ─────────────────────────────────
//
// jsdom parses SVG but never lays it out, so `getBBox()` is absent and text has
// no measurable size. Mermaid needs exactly two things from it: how wide a
// label is (to size a node — dagre does the actual layout, in pure JS, from
// those sizes) and the union box of the finished drawing (to write `viewBox`).
// Both are reconstructed below from attributes.
//
// ponytail: character width is a constant, not a font metric. Real glyph
// advances would need an actual font stack; the PRD already accepts that these
// diagrams "look slightly different from the web UI's", and a constant that
// slightly OVER-estimates is the safe direction — labels get a roomy box rather
// than overflowing a tight one. If a diagram ever comes out visibly loose, the
// upgrade path is a per-character advance table for the default font.
const CHAR_W = 8.4; // ≈ trebuchet ms at the default 16px
const LINE_H = 18;

const numAttr = (el, name) => {
  const v = parseFloat(el.getAttribute?.(name));
  return Number.isFinite(v) ? v : 0;
};

const isTspan = (el) => (el.tagName || "").toLowerCase() === "tspan";

/** The box an element occupies on its own, ignoring its children. */
function selfBox(el) {
  const tag = (el.tagName || "").toLowerCase();

  if (tag === "text" || tag === "tspan") {
    // Mermaid emits one direct-child tspan per LINE (each wrapping further
    // tspans for styling), so rows are counted from direct children only —
    // walking every descendant tspan would double the height of every label.
    const rows = [...(el.children ?? [])].filter(isTspan);
    const width = rows.length
      ? Math.max(...rows.map((r) => (r.textContent || "").length * CHAR_W))
      : (el.textContent || "").length * CHAR_W;
    return { x: 0, y: 0, width, height: Math.max(1, rows.length) * LINE_H };
  }

  if (tag === "rect" || tag === "image" || tag === "foreignobject") {
    return {
      x: numAttr(el, "x"),
      y: numAttr(el, "y"),
      width: numAttr(el, "width"),
      height: numAttr(el, "height"),
    };
  }
  if (tag === "circle") {
    const r = numAttr(el, "r");
    return { x: numAttr(el, "cx") - r, y: numAttr(el, "cy") - r, width: 2 * r, height: 2 * r };
  }
  if (tag === "ellipse") {
    const rx = numAttr(el, "rx");
    const ry = numAttr(el, "ry");
    return { x: numAttr(el, "cx") - rx, y: numAttr(el, "cy") - ry, width: 2 * rx, height: 2 * ry };
  }
  if (tag === "line") {
    const x1 = numAttr(el, "x1");
    const x2 = numAttr(el, "x2");
    const y1 = numAttr(el, "y1");
    const y2 = numAttr(el, "y2");
    return {
      x: Math.min(x1, x2),
      y: Math.min(y1, y2),
      width: Math.abs(x2 - x1),
      height: Math.abs(y2 - y1),
    };
  }
  if (tag === "path" || tag === "polygon" || tag === "polyline") {
    // Coordinate pairs out of `d`/`points` — enough for the union box, which is
    // all a viewBox needs. Curve control points sit outside the true hull, so
    // this can only ever over-estimate, never clip the drawing.
    const source = el.getAttribute?.("d") || el.getAttribute?.("points") || "";
    const nums = (source.match(/-?\d*\.?\d+(?:e-?\d+)?/gi) || []).map(Number).filter(Number.isFinite);
    if (nums.length < 2) return null;
    const xs = nums.filter((_, i) => i % 2 === 0);
    const ys = nums.filter((_, i) => i % 2 === 1);
    return {
      x: Math.min(...xs),
      y: Math.min(...ys),
      width: Math.max(...xs) - Math.min(...xs),
      height: Math.max(...ys) - Math.min(...ys),
    };
  }
  return null;
}

/** `translate(x, y)` off an element's own transform. */
function translateOf(el) {
  const m = /translate\(\s*(-?[\d.]+)(?:\s*[ ,]\s*(-?[\d.]+))?/.exec(el.getAttribute?.("transform") || "");
  return m ? { x: parseFloat(m[1]), y: parseFloat(m[2] || "0") } : { x: 0, y: 0 };
}

const union = (a, b) => {
  if (!a) return b;
  if (!b) return a;
  const x = Math.min(a.x, b.x);
  const y = Math.min(a.y, b.y);
  return {
    x,
    y,
    width: Math.max(a.x + a.width, b.x + b.width) - x,
    height: Math.max(a.y + a.height, b.y + b.height) - y,
  };
};

function boundingBox(el) {
  const tag = (el.tagName || "").toLowerCase();
  // Definitions are never painted, and <style> holds kilobytes of CSS text that
  // would otherwise be measured as if it were a visible label.
  if (tag === "style" || tag === "defs" || tag === "marker" || tag === "script") return null;

  let box = selfBox(el);
  for (const child of el.children ?? []) {
    const childBox = boundingBox(child);
    if (!childBox) continue;
    const offset = translateOf(child);
    box = union(box, {
      x: childBox.x + offset.x,
      y: childBox.y + offset.y,
      width: childBox.width,
      height: childBox.height,
    });
  }
  return box;
}

// ── the DOM ───────────────────────────────────────────────────────────────

function installDom() {
  const dom = new JSDOM("<!doctype html><html><body></body></html>", { pretendToBeVisual: true });
  const { window } = dom;

  const proto = window.SVGElement.prototype;
  proto.getBBox = function () {
    return boundingBox(this) ?? { x: 0, y: 0, width: 0, height: 0 };
  };
  proto.getComputedTextLength = function () {
    return (this.textContent || "").length * CHAR_W;
  };
  // Mermaid only ever uses this to map coordinates; an identity matrix is right
  // because nothing here is scrolled or scaled by a real viewport.
  proto.getScreenCTM = function () {
    return { a: 1, b: 0, c: 0, d: 1, e: 0, f: 0, inverse() { return this; } };
  };

  // Mermaid reads these off the global scope, not off an injected window.
  globalThis.window = window;
  globalThis.document = window.document;
  for (const key of Object.getOwnPropertyNames(window)) {
    if (key === "window" || key === "document" || key in globalThis) continue;
    try {
      globalThis[key] = window[key];
    } catch {
      // A few jsdom globals are getter-only; none of them are ones mermaid reads.
    }
  }
  return window;
}

// ── the theme CSS, inlined ────────────────────────────────────────────────
//
// Mermaid paints entirely through a `<style>` block: a node's rect is
// `<rect class="basic label-container" style="">` and its fill lives in a CSS
// rule. `flutter_svg` has no CSS engine — `vector_graphics_compiler` reports
// `<style/>` as an unhandled element — so the client would fall back to SVG's
// own defaults and draw every node as a SOLID BLACK box with black text inside
// it, and every edge with no stroke at all, i.e. invisible. That is not a
// styling difference the PRD's "looks slightly different" covers; it is the
// diagram not being readable.
//
// So the cascade is resolved HERE, where a real CSSOM already exists, and the
// result is written onto the elements as presentation attributes. jsdom does
// the CSS parsing and the selector matching; this only walks the answer.
//
// The arrowheads are a genuine casualty: they are `<marker>` definitions, which
// `flutter_svg` does not implement either, so edges arrive as plain lines with
// the direction carried by the layout. That one IS in the "slightly different"
// budget — a black rectangle is not.

/** The id mermaid renders under. Every theme rule it writes is scoped to it,
 *  and every generated element id is prefixed with it. */
const RENDER_ID = "stackboard-mermaid";

/** That id at the head of a selector — see [inlineThemeCss]. The lookahead is
 *  what keeps it off `#stackboard-mermaid_flowchart-v2-pointEnd`. */
const SELECTOR_ROOT = new RegExp(`^#${RENDER_ID}(?![\\w-])`);

/** What SVG can say as an attribute and `flutter_svg` reads. Everything else in
 *  the theme sheet is layout or text decoration it ignores anyway. */
const PAINT_PROPS = [
  "fill",
  "fill-opacity",
  "stroke",
  "stroke-width",
  "stroke-dasharray",
  "stroke-linecap",
  "stroke-linejoin",
  "stroke-opacity",
  "opacity",
  "color",
  "font-family",
  "font-size",
  "font-weight",
  "font-style",
  "text-anchor",
  "dominant-baseline",
];

/** Copy every paint property a declaration sets onto [el] as an attribute. */
function applyDeclaration(el, declaration) {
  for (const prop of PAINT_PROPS) {
    const value = declaration.getPropertyValue(prop);
    if (value) el.setAttribute(prop, value);
  }
}

const SVG_NS = "http://www.w3.org/2000/svg";

/**
 * Rewrite each flowchart node's label as one absolutely-positioned, multi-LINE
 * `<text>`.
 *
 * This is the second thing `flutter_svg` cannot draw, after `<foreignObject>`
 * (which `htmlLabels: false` already removed). Mermaid positions a label with
 * `em` units (`<tspan x="0" y="-0.1em" dy="1.1em">`) and nests one inner tspan
 * PER WORD, and `vector_graphics_compiler` resolves neither — so every label
 * collapses onto one baseline and the diagram comes back with its boxes right
 * and its text piled up. The shape the client CAN draw is flat `<tspan>`s in
 * user units with absolute x/y.
 *
 * Mermaid wraps a long label into one `.row` outer tspan PER LINE, sized so each
 * line fits the node's width; those lines are PRESERVED (one output tspan each),
 * because collapsing them to a single string overflows the box AND drops the
 * space at every wrap point ("freeze"+"the" → "freezethe"). Each line's own text
 * keeps its inner spacing. A node's rect is symmetric about its origin, so the
 * box centre is exactly the node group's accumulated translate — no `getBBox`.
 * Only NODE labels are handled: edge labels carry their offset on a descendant
 * and this project's graphs have none, so they are left as mermaid wrote them.
 */
function flattenNodeLabels(root) {
  const doc = root.ownerDocument;
  const overlay = doc.createElementNS(SVG_NS, "g");
  overlay.setAttribute("class", "fl-node-labels");
  for (const node of root.querySelectorAll(".node")) {
    const text = node.querySelector("text");
    if (!text) continue;
    // One entry per wrapped line: the ".row" outer tspans, else the whole text.
    const rowEls = [...(text.children ?? [])].filter(isTspan);
    const lines = (rowEls.length ? rowEls.map((r) => r.textContent) : [text.textContent])
      .map((s) => (s || "").replace(/\s+/g, " ").trim())
      .filter((s) => s.length);
    if (!lines.length) continue;

    // Absolute centre = the translate accumulated from the root down to the
    // node. Every group between them is untransformed, but summing is what keeps
    // that an observation rather than an assumption.
    let cx = 0;
    let cy = 0;
    for (let el = node; el && el !== root.parentNode; el = el.parentNode) {
      const t = translateOf(el);
      cx += t.x;
      cy += t.y;
    }

    const fontSize = parseFloat(text.getAttribute("font-size")) || 16;
    const lineH = fontSize * 1.2;
    // Centre the block of lines on the box centre; flutter_svg ignores
    // `dominant-baseline`, so each baseline is placed by hand (~0.34em below the
    // line's middle).
    const firstBaseline = cy - ((lines.length - 1) * lineH) / 2 + fontSize * 0.34;

    const out = doc.createElementNS(SVG_NS, "text");
    out.setAttribute("x", String(cx));
    out.setAttribute("text-anchor", "middle");
    for (const prop of ["fill", "font-family", "font-size", "font-weight", "font-style"]) {
      const value = text.getAttribute(prop);
      if (value) out.setAttribute(prop, value);
    }
    lines.forEach((line, i) => {
      const tspan = doc.createElementNS(SVG_NS, "tspan");
      tspan.setAttribute("x", String(cx));
      tspan.setAttribute("y", String(firstBaseline + i * lineH));
      tspan.textContent = line;
      out.appendChild(tspan);
    });
    overlay.appendChild(out);
    text.parentNode?.removeChild(text); // drop mermaid's unrenderable original
  }
  if (overlay.childNodes.length) root.appendChild(overlay);
}

/**
 * Resolve the diagram's `<style>` into presentation attributes and drop it.
 *
 * ponytail: the cascade is source order plus "an element's own `style=""` wins",
 * not real specificity. Mermaid's theme sheet is one flat block of similarly
 * specific class rules, so the two agree in practice; if a theme ever lands
 * where they do not, sorting the rules by specificity before this loop is the
 * upgrade path and the only thing that changes.
 */
function inlineThemeCss(window, svgText) {
  const doc = new window.DOMParser().parseFromString(svgText, "image/svg+xml");
  const root = doc.documentElement;
  // `DOMParser` reports a parse failure as a `<parsererror>` root rather than by
  // throwing. Mermaid's own output is well-formed by construction, so this is
  // only reachable if a future mermaid emits something jsdom will not parse —
  // and then the right answer is the SVG exactly as mermaid wrote it, not a
  // walk of an error document.
  if (root.localName === "parsererror") return svgText;
  const styleElements = [...root.getElementsByTagName("style")];
  if (styleElements.length === 0) return svgText;

  // A `<style>` only exposes `.sheet` once it is in a live document, and the
  // one parsed above is not that — so the CSS is parsed by mounting a copy.
  const holder = window.document.createElement("style");
  holder.textContent = styleElements.map((el) => el.textContent).join("\n");
  window.document.head.appendChild(holder);

  for (const rule of holder.sheet?.cssRules ?? []) {
    if (!rule.selectorText) continue; // @media, @font-face: nothing painted here
    for (const part of rule.selectorText.split(",")) {
      // Every rule mermaid writes is scoped to the diagram's own id, and jsdom's
      // selector engine does not treat `id` as an ID attribute in an XML
      // document — so `#stackboard-mermaid .node rect` matches nothing. This
      // document IS that diagram, which makes dropping the prefix exact.
      const scoped = part.trim().replace(SELECTOR_ROOT, "").trim();
      if (!scoped) {
        applyDeclaration(root, rule.style);
        continue;
      }
      let matched;
      try {
        matched = root.querySelectorAll(scoped);
      } catch {
        continue; // a selector nwsapi cannot parse styles nothing, silently
      }
      for (const el of matched) applyDeclaration(el, rule.style);
    }
  }
  holder.remove();

  // An element's own `style=""` beats the sheet, so it is applied last —
  // mermaid uses it for the per-node overrides a `style A fill:#f9f` writes.
  for (const el of root.querySelectorAll("[style]")) applyDeclaration(el, el.style);

  for (const el of styleElements) el.remove();

  // Labels last, so each one's fill/font are already presentation attributes to
  // copy onto the flat text that replaces it.
  flattenNodeLabels(root);
  return new window.XMLSerializer().serializeToString(root);
}

// ── render ────────────────────────────────────────────────────────────────

async function readStdin() {
  const chunks = [];
  for await (const chunk of process.stdin) chunks.push(chunk);
  return Buffer.concat(chunks).toString("utf8");
}


/**
 * Write the one JSON answer and WAIT for it to leave.
 *
 * On macOS, `process.stdout` is ASYNCHRONOUS when it is a pipe, which is what
 * the parent gives it. `process.exit()` does not flush what is still queued, so
 * a bare write-then-exit truncates every answer larger than the 64KB pipe
 * buffer at exactly 65536 bytes — the parent's `JSON.parse` then throws and a
 * perfectly valid diagram comes back as a 500. That is ~35 edges of a plain
 * flowchart, i.e. an ordinary architecture diagram. Awaiting the write callback
 * is the flush; the exit still has to happen afterwards because
 * `pretendToBeVisual` leaves a requestAnimationFrame timer holding the loop
 * open.
 */
const reply = (payload) =>
  new Promise((resolve) => process.stdout.write(`${JSON.stringify(payload)}\n`, resolve));

const messageOf = (err) => (err?.message ? String(err.message) : String(err));

try {
  const { source } = JSON.parse(await readStdin());
  if (typeof source !== "string" || !source.trim()) {
    await reply({ ok: false, kind: "source", message: "source is empty" });
    process.exit(0);
  }

  const window = installDom();
  const mermaid = (await import("mermaid")).default;
  mermaid.initialize({
    startOnLoad: false,
    // The only client is the dark-themed Flutter app, so render for it: the
    // default theme paints label text #333 (near-invisible on the client's
    // background), the dark theme paints it #ccc. Node fills are unaffected —
    // the orchestrator's classDefs override them with `!important`.
    theme: "dark",
    // The source is a fence out of a user's own markdown, but it still reaches
    // here over HTTP; `strict` runs mermaid's DOMPurify pass over the output.
    securityLevel: "strict",
    // MANDATORY, and the reason this endpoint exists at all: HTML labels are
    // drawn in a <foreignObject>, which flutter_svg cannot render. Set on the
    // per-diagram configs as well as the top level, because each renderer reads
    // its own.
    htmlLabels: false,
    flowchart: { htmlLabels: false },
    class: { htmlLabels: false },
    // Mermaid's own logger, quietened — it is chatty at the default level and
    // every line of it is noise in the server log.
    logLevel: "error",
  });

  // `parse` is the diagram's own grammar check, and it is the ONLY failure here
  // that is the caller's fault — so it is the only one reported as `source`.
  // installDom(), the dynamic import and a crash inside render() are all
  // renderer faults; telling the client its diagram is invalid would be a lie,
  // and their messages can name host paths (a failed import reads "Cannot find
  // package ... imported from /Users/...").
  try {
    await mermaid.parse(source);
  } catch (err) {
    await reply({ ok: false, kind: "source", message: messageOf(err) });
    process.exit(0);
  }

  const { svg } = await mermaid.render(RENDER_ID, source);

  if (/<foreignObject/i.test(svg)) {
    // Belt and braces: a diagram type that ignores `htmlLabels: false` would
    // ship SVG the client silently cannot draw. That is this host's rendering
    // config failing to take, not a bad diagram, so it is a renderer fault.
    await reply({ ok: false, kind: "renderer", message: "the diagram rendered HTML labels, which the client cannot draw" });
    process.exit(0);
  }
  await reply({ ok: true, svg: inlineThemeCss(window, svg) });
} catch (err) {
  await reply({ ok: false, kind: "renderer", message: messageOf(err) });
}
process.exit(0);
