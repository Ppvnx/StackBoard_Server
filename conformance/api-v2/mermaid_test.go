//go:build conformance

package apiv2

// POST /api/v2/mermaid — server-side diagram rendering (M2-F3, D18).
//
// The Flutter client has no Mermaid renderer, so this endpoint is the whole of D18's host half:
// source in, SVG out. A 200 here is more than "the route answered" — the v2 route wrapper validated
// the payload against its schema before shipping it, and a mismatch would have come back 500.
//
// The four properties that matter, each asserted on the RESPONSE rather than on the renderer:
//
//   - it renders. Real SVG, carrying the diagram's own labels.
//   - no `<foreignObject>`. `flutter_svg` cannot draw one: the difference between the client
//     showing a diagram and showing nothing.
//   - a bad diagram is a bad REQUEST. The v2 error shape with a code, not a 500, and not the
//     renderer's stderr forwarded to the caller.
//   - a repeat is served from cache, observed through `cached`. A fresh source must come back
//     `cached: false` again, so the flag has to track the source hash rather than "not the first call".

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const (
	// mermaidSource is the acceptance criterion's own diagram.
	mermaidSource = "graph LR; A-->B"
	// mermaidOtherSource is a second, different diagram — the control for the cache assertion.
	mermaidOtherSource = "graph TD; Start-->Finish"
)

// mermaidBigSource renders to an SVG that comfortably clears 64KB — the size of a pipe buffer, and
// the size at which the renderer used to lose its answer: an exit before the pipe drained cut the
// JSON off at exactly 65536 bytes and a valid diagram came back as a 500. It started at around 35
// edges; 60 renders to ~90KB.
func mermaidBigSource() string {
	lines := []string{"graph LR;"}
	for i := 0; i < 60; i++ {
		lines = append(lines, fmt.Sprintf("  N%d-->N%d", i, i+1))
	}
	return strings.Join(lines, "\n")
}

func mermaidPost(t *testing.T, source string) Res {
	t.Helper()
	return Do(t, "POST", "/api/v2/mermaid", J{"source": source})
}

func TestMermaid(t *testing.T) {
	t.Run("POST /api/v2/mermaid", func(t *testing.T) {
		// Sequential and in this order: the cache assertions below are about what the SECOND request
		// for a source does, which only means anything if the first one has already finished.
		first := mermaidPost(t, mermaidSource)
		repeat := mermaidPost(t, mermaidSource)
		other := mermaidPost(t, mermaidOtherSource)
		big := mermaidPost(t, mermaidBigSource())
		invalid := mermaidPost(t, "graph LR; A-- ")
		empty := mermaidPost(t, "")
		svg := first.JSON.Get("svg").Str()

		t.Run("renders a valid diagram to SVG", func(t *testing.T) {
			Status(t, first, 200)
			Eq(t, first.JSON.Get("svg").Type(), "string")
			Match(t, svg, `^<svg[\s>]`, "the payload should be an SVG document")
			Match(t, svg, `</svg>\s*$`)
		})

		t.Run("returns exactly the declared fields", func(t *testing.T) {
			// The schema strips what it does not declare, so nothing internal leaks.
			Eq(t, first.JSON.Keys(), A{"cached", "svg"})
		})

		t.Run("draws the diagram that was asked for", func(t *testing.T) {
			// Not just "some SVG": the graph's own node labels have to be in it, as real SVG text. Each
			// line of a label is its own `<tspan>`.
			var labels []string
			for _, m := range regexp.MustCompile(`<tspan[^>]*>([^<]+)</tspan>`).FindAllStringSubmatch(svg, -1) {
				labels = append(labels, strings.TrimSpace(m[1]))
			}
			True(t, slices.Contains(labels, "A"), "node A is missing from the rendered SVG (labels: %v)", labels)
			True(t, slices.Contains(labels, "B"), "node B is missing from the rendered SVG (labels: %v)", labels)
		})

		t.Run("renders labels flutter_svg can position — absolute px, no em units", func(t *testing.T) {
			// The bug this guards: mermaid positions a label with `em` units and one nested `<tspan>` per
			// word, and `vector_graphics_compiler` resolves neither — so every label collapses onto one
			// baseline. The renderer rewrites each label as one `<text text-anchor="middle">` of
			// absolute-px line `<tspan>`s.
			NoMatch(t, svg, `<tspan[^>]*[xy]="[-\d.]+em"[^>]*>[^<]+</tspan>`,
				"a non-empty label is still positioned in em units, which flutter_svg drops")
			line := regexp.MustCompile(`<tspan\b[^>]*>A</tspan>`).FindString(svg)
			True(t, line != "", "node A's label line is not a <tspan>")
			Match(t, line, `\sx="[-\d.]+"`, "the line needs an absolute x")
			Match(t, line, `\sy="[-\d.]+"`, "the line needs an absolute y")
			Match(t, svg, `<text\b[^>]*\stext-anchor="middle"`, "labels centre on their box")
		})

		t.Run("wraps a long label into lines, keeping the space at each wrap point", func(t *testing.T) {
			// Mermaid wraps a label to fit the node and this renderer must preserve those lines:
			// collapsing them to one string overflows the box AND glues the words at each wrap
			// ("freeze"+"the" → "freezethe").
			long := "Design and freeze the event ingestor contract end to end"
			res := mermaidPost(t, fmt.Sprintf("flowchart LR\n  n1[\"%s\"]\n  n2[\"x\"]\n  n1 --> n2", long))
			Status(t, res, 200)
			// The <text> that carries the long label (the one with more than one line).
			var wrapped []string
			tspan := regexp.MustCompile(`<tspan[^>]*>([^<]*)</tspan>`)
			for _, m := range regexp.MustCompile(`<text\b[^>]*>([\s\S]*?)</text>`).FindAllStringSubmatch(res.JSON.Get("svg").Str(), -1) {
				var lines []string
				for _, l := range tspan.FindAllStringSubmatch(m[1], -1) {
					if strings.TrimSpace(l[1]) != "" {
						lines = append(lines, l[1])
					}
				}
				if len(lines) > 1 {
					wrapped = lines
					break
				}
			}
			True(t, wrapped != nil, "the long label did not wrap into multiple lines")
			// Every original word is present with its spaces — no wrap-point gluing.
			Eq(t, regexp.MustCompile(`\s+`).Split(strings.Join(wrapped, " "), -1), strings.Split(long, " "))
		})

		t.Run("emits no <foreignObject> — the client cannot draw one", func(t *testing.T) {
			// Mermaid wraps HTML labels in a <foreignObject> by default and flutter_svg does not implement
			// it, so the host must render with htmlLabels: false.
			NoMatch(t, svg, `(?i)<foreignObject`, "the SVG contains a <foreignObject>, which flutter_svg cannot render")
			NoMatch(t, other.JSON.Get("svg").Str(), `(?i)<foreignObject`)
		})

		t.Run("resolves the theme CSS into attributes the client can draw", func(t *testing.T) {
			// Mermaid paints through a `<style>` block and `flutter_svg` has no CSS engine, so an SVG that
			// still carried one would draw every node as a solid BLACK box and every edge with no stroke.
			NoMatch(t, svg, `(?i)<style[\s>]`, "the SVG still carries a <style> block")

			rect := regexp.MustCompile(`<rect\b[^>]*class="[^"]*label-container[^"]*"[^>]*>`).FindString(svg)
			True(t, rect != "", "no node rect in the rendered SVG")
			Match(t, rect, `\sfill="[^"]+"`, "a node's fill has to be on the element itself")
			Match(t, rect, `\sstroke="[^"]+"`)

			// The edge is the one that would vanish outright: SVG's default stroke is none.
			edge := regexp.MustCompile(`<path\b[^>]*class="[^"]*flowchart-link[^"]*"[^>]*>`).FindString(svg)
			True(t, edge != "", "no edge path in the rendered SVG")
			Match(t, edge, `\sstroke="[^"]+"`)

			// And the label, which shares the node's box.
			Match(t, svg, `<text\b[^>]*\sfill="[^"]+"`, "a label's fill has to be on the element")
		})

		t.Run("serves a repeat request for the same source from cache", func(t *testing.T) {
			Eq(t, first.JSON.Get("cached"), false, "the first render of a source cannot be a cache hit")
			Status(t, repeat, 200)
			Eq(t, repeat.JSON.Get("cached"), true, "a second request for the same source should not re-render")
			Eq(t, repeat.JSON.Get("svg"), svg, "a cache hit must return the same SVG")
		})

		t.Run("keys the cache on the source, not on having rendered before", func(t *testing.T) {
			// Without this, `cached` could be a flag that flips after the first call and the test above
			// would still pass while nothing was actually keyed.
			Status(t, other, 200)
			Eq(t, other.JSON.Get("cached"), false, "a source never seen before must be rendered, not served")
			Ne(t, other.JSON.Get("svg"), svg)
		})

		t.Run("returns a diagram whose SVG is larger than a 64KB pipe buffer, intact", func(t *testing.T) {
			Status(t, big, 200)
			bigSVG := big.JSON.Get("svg").Str()
			True(t, len(bigSVG) > 65_536, "the regression only bites above 64KB; this SVG is only %d bytes", len(bigSVG))
			// A truncated reply fails the parse first and the route answers 500 — but assert the tail
			// anyway, so a future truncation that happens to stay parseable cannot pass either.
			Match(t, bigSVG, `</svg>\s*$`, "the SVG is cut off: no closing tag")
			// The LAST node of the graph, i.e. the far end of the payload.
			Match(t, bigSVG, `<tspan[^>]*>N60</tspan>`, "the tail of the diagram is missing")
		})

		t.Run("answers an invalid diagram with the v2 error shape, not a 500", func(t *testing.T) {
			Status(t, invalid, 400, "a diagram mermaid rejects is a bad request")
			Eq(t, invalid.JSON.Get("error", "code"), "invalid_request")
			Eq(t, invalid.JSON.Get("error", "message").Type(), "string")
			True(t, invalid.JSON.Get("error", "message").Len() > 0)
			True(t, !invalid.JSON.Has("svg"), "a failed render must not ship a partial diagram")
		})

		t.Run("does not forward the renderer's stderr to the caller", func(t *testing.T) {
			// The message is mermaid's own diagnostic, deliberately kept because it names the offending
			// line. A stack trace is what must never get out.
			message := invalid.JSON.Get("error", "message").Str()
			NoMatch(t, message, `\n\s+at\s`, "the error carries a stack trace")
			NoMatch(t, message, `node:internal|node_modules`, "the error leaks host paths")
		})

		t.Run("rejects an empty source at the body schema", func(t *testing.T) {
			Status(t, empty, 400)
			Eq(t, empty.JSON.Get("error", "code"), "invalid_request")
		})
	})
}
