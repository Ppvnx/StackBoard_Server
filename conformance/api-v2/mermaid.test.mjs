/**
 * POST /api/v2/mermaid — server-side diagram rendering (M2-F3, D18).
 *
 * The Flutter client has no Mermaid renderer, so this endpoint is the whole of
 * D18's host half: source in, SVG out. It runs against the isolated harness
 * host, so a 200 here is more than "the route answered" — the v2 route wrapper
 * validated the payload against `mermaidSchema` before shipping it, and a
 * mismatch would have come back 500.
 *
 * The four properties that matter, and why each is asserted on the RESPONSE
 * rather than on the renderer:
 *
 *   - it renders. Real SVG, carrying the diagram's own labels.
 *   - no `<foreignObject>`. `flutter_svg` cannot draw one, so this is not a
 *     cosmetic preference — it is the difference between the client showing a
 *     diagram and showing nothing.
 *   - a bad diagram is a bad REQUEST. The v2 error shape with a code, not a
 *     500, and not the renderer's stderr forwarded to the caller.
 *   - a repeat is served from cache, observed through `cached`. The third
 *     request below is what makes that a real assertion instead of a mirror of
 *     the implementation: a fresh source must come back `cached: false` again,
 *     so the flag has to track the source hash rather than "not the first call".
 */
import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { BASE_URL, startHost, stopHost } from "../helpers/host.mjs";

/** The acceptance criterion's own diagram. */
const SOURCE = "graph LR; A-->B";
/** A second, different diagram — the control for the cache assertion. */
const OTHER_SOURCE = "graph TD; Start-->Finish";
/**
 * A diagram whose rendered SVG comfortably clears 64KB — the size of a pipe
 * buffer, and the size at which the renderer used to lose its answer.
 *
 * The child process writes its reply to a pipe, and on macOS that write is
 * asynchronous: an exit before it drains cut the JSON off at exactly 65536
 * bytes, so the parent's parse threw and a perfectly valid diagram came back
 * as a 500. It was a race, so it surfaced intermittently, and it started at
 * around 35 edges — an ordinary architecture diagram, which is precisely what
 * this endpoint is for. 60 edges renders to ~90KB and is well past it.
 */
const BIG_SOURCE = `graph LR;\n${Array.from({ length: 60 }, (_, i) => `  N${i}-->N${i + 1}`).join("\n")}`;

const post = async (body) => {
  const res = await fetch(`${BASE_URL}/api/v2/mermaid`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
  });
  return { status: res.status, body: await res.json() };
};

describe("POST /api/v2/mermaid", () => {
  let host;
  let first;
  let repeat;
  let other;
  let invalid;
  let empty;
  let big;

  before(async () => {
    host = await startHost();
    // Sequential and in this order: the cache assertions below are about what
    // the SECOND request for a source does, which only means anything if the
    // first one has already finished.
    first = await post({ source: SOURCE });
    repeat = await post({ source: SOURCE });
    other = await post({ source: OTHER_SOURCE });
    big = await post({ source: BIG_SOURCE });
    invalid = await post({ source: "graph LR; A-- " });
    empty = await post({ source: "" });
  });

  after(async () => {
    await stopHost(host);
  });

  it("renders a valid diagram to SVG", () => {
    assert.equal(first.status, 200, `expected 200, got ${first.status}: ${JSON.stringify(first.body)}`);
    assert.equal(typeof first.body.svg, "string");
    assert.match(first.body.svg, /^<svg[\s>]/, "the payload should be an SVG document");
    assert.match(first.body.svg, /<\/svg>\s*$/);
  });

  it("returns exactly the declared fields", () => {
    // zod strips what the schema does not declare, so nothing internal leaks.
    assert.deepEqual(Object.keys(first.body).sort(), ["cached", "svg"]);
  });

  it("draws the diagram that was asked for", () => {
    // Not just "some SVG": the graph's own node labels have to be in it, as
    // real SVG text. An empty or error diagram would pass a length check. Each
    // line of a label is its own `<tspan>` (see the flutter-safe-labels test).
    const labels = [...first.body.svg.matchAll(/<tspan[^>]*>([^<]+)<\/tspan>/g)].map((m) => m[1].trim());
    assert.ok(labels.includes("A"), `node A is missing from the rendered SVG (labels: ${labels})`);
    assert.ok(labels.includes("B"), `node B is missing from the rendered SVG (labels: ${labels})`);
  });

  it("renders labels flutter_svg can position — absolute px, no em units", () => {
    // The bug this guards: mermaid positions a label with `em` units and one
    // nested `<tspan>` per word, and `vector_graphics_compiler` resolves neither
    // — so every label collapses onto one baseline and the diagram arrives with
    // its boxes right and its text piled up. The renderer rewrites each label as
    // one `<text text-anchor="middle">` of absolute-px line `<tspan>`s.
    assert.ok(
      !/<tspan[^>]*[xy]="[-\d.]+em"[^>]*>[^<]+<\/tspan>/.test(first.body.svg),
      "a non-empty label is still positioned in em units, which flutter_svg drops"
    );
    const line = /<tspan\b[^>]*>A<\/tspan>/.exec(first.body.svg)?.[0];
    assert.ok(line, "node A's label line is not a <tspan>");
    assert.match(line, /\sx="[-\d.]+"/, "the line needs an absolute x");
    assert.match(line, /\sy="[-\d.]+"/, "the line needs an absolute y");
    assert.match(first.body.svg, /<text\b[^>]*\stext-anchor="middle"/, "labels centre on their box");
  });

  it("wraps a long label into lines, keeping the space at each wrap point", async () => {
    // Mermaid wraps a label to fit the node and this renderer must preserve
    // those lines: collapsing them to one string overflows the box AND glues the
    // words at each wrap ("freeze"+"the" → "freezethe"). Assert a multi-word
    // label survives as several lines whose words are all still separated.
    const long = "Design and freeze the event ingestor contract end to end";
    const res = await post({ source: `flowchart LR\n  n1["${long}"]\n  n2["x"]\n  n1 --> n2` });
    assert.equal(res.status, 200, JSON.stringify(res.body).slice(0, 300));
    // The <text> that carries the long label (the one with more than one line).
    const texts = [...res.body.svg.matchAll(/<text\b[^>]*>([\s\S]*?)<\/text>/g)];
    const wrapped = texts
      .map((m) => [...m[1].matchAll(/<tspan[^>]*>([^<]*)<\/tspan>/g)].map((t) => t[1]).filter((s) => s.trim()))
      .find((lines) => lines.length > 1);
    assert.ok(wrapped, "the long label did not wrap into multiple lines");
    // Every original word is present with its spaces — no wrap-point gluing.
    assert.deepEqual(wrapped.join(" ").split(/\s+/), long.split(" "));
  });

  it("emits no <foreignObject> — the client cannot draw one", () => {
    // Mermaid wraps HTML labels in a <foreignObject> by default and flutter_svg
    // does not implement it, so the host must render with htmlLabels: false.
    assert.ok(
      !/<foreignObject/i.test(first.body.svg),
      "the SVG contains a <foreignObject>, which flutter_svg cannot render"
    );
    assert.ok(!/<foreignObject/i.test(other.body.svg));
  });

  it("resolves the theme CSS into attributes the client can draw", () => {
    // Mermaid paints through a `<style>` block and `flutter_svg` has no CSS
    // engine, so an SVG that still carried one would draw every node as a solid
    // BLACK box with black text in it and every edge with no stroke at all —
    // invisible. Not a styling nuance: the diagram would not be readable.
    assert.ok(!/<style[\s>]/i.test(first.body.svg), "the SVG still carries a <style> block");

    const rect = /<rect\b[^>]*class="[^"]*label-container[^"]*"[^>]*>/.exec(first.body.svg)?.[0];
    assert.ok(rect, "no node rect in the rendered SVG");
    assert.match(rect, /\sfill="[^"]+"/, "a node's fill has to be on the element itself");
    assert.match(rect, /\sstroke="[^"]+"/);

    // The edge is the one that would vanish outright: SVG's default stroke is
    // none, so an unstyled path paints nothing at all.
    const edge = /<path\b[^>]*class="[^"]*flowchart-link[^"]*"[^>]*>/.exec(first.body.svg)?.[0];
    assert.ok(edge, "no edge path in the rendered SVG");
    assert.match(edge, /\sstroke="[^"]+"/);

    // And the label, which shares the node's box.
    assert.match(first.body.svg, /<text\b[^>]*\sfill="[^"]+"/, "a label's fill has to be on the element");
  });

  it("serves a repeat request for the same source from cache", () => {
    assert.equal(first.body.cached, false, "the first render of a source cannot be a cache hit");
    assert.equal(repeat.status, 200);
    assert.equal(repeat.body.cached, true, "a second request for the same source should not re-render");
    assert.equal(repeat.body.svg, first.body.svg, "a cache hit must return the same SVG");
  });

  it("keys the cache on the source, not on having rendered before", () => {
    // Without this, `cached` could be a flag that flips after the first call
    // and the test above would still pass while nothing was actually keyed.
    assert.equal(other.status, 200);
    assert.equal(other.body.cached, false, "a source never seen before must be rendered, not served");
    assert.notEqual(other.body.svg, first.body.svg);
  });

  it("returns a diagram whose SVG is larger than a 64KB pipe buffer, intact", () => {
    assert.equal(big.status, 200, `expected 200, got ${big.status}: ${JSON.stringify(big.body).slice(0, 400)}`);
    assert.ok(
      big.body.svg.length > 65_536,
      `the regression only bites above 64KB; this SVG is only ${big.body.svg.length} bytes`
    );
    // A truncated reply never reaches here — the parent's JSON.parse throws
    // first and the route answers 500 — but assert the tail anyway, so a future
    // truncation that happens to stay parseable cannot pass either.
    assert.match(big.body.svg, /<\/svg>\s*$/, "the SVG is cut off: no closing tag");
    // The LAST node of the graph, i.e. the far end of the payload.
    assert.match(big.body.svg, /<tspan[^>]*>N60<\/tspan>/, "the tail of the diagram is missing");
  });

  it("answers an invalid diagram with the v2 error shape, not a 500", () => {
    assert.equal(
      invalid.status,
      400,
      `a diagram mermaid rejects is a bad request, got ${invalid.status}: ${JSON.stringify(invalid.body)}`
    );
    assert.equal(invalid.body.error?.code, "invalid_request");
    assert.equal(typeof invalid.body.error?.message, "string");
    assert.ok(invalid.body.error.message.length > 0);
    assert.ok(!("svg" in invalid.body), "a failed render must not ship a partial diagram");
  });

  it("does not forward the renderer's stderr to the caller", () => {
    // The message is mermaid's own diagnostic, deliberately kept because it
    // names the offending line. A stack trace is what must never get out.
    const { message } = invalid.body.error;
    assert.ok(!/\n\s+at\s/.test(message), `the error carries a stack trace:\n${message}`);
    assert.ok(!/node:internal|node_modules/.test(message), `the error leaks host paths:\n${message}`);
  });

  it("rejects an empty source at the body schema", () => {
    assert.equal(empty.status, 400);
    assert.equal(empty.body.error?.code, "invalid_request");
  });
});
