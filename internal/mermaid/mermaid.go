// Package mermaid is lib/mermaid.ts + POST /api/v2/mermaid: Mermaid source → pure SVG (no
// <foreignObject>, which flutter_svg cannot draw), memoised on sha256(source) (FIFO-evicted at 200).
//
// Mermaid is a browser library, so it renders in one: a headless Chrome per render (ssobrowser's
// RunHeadless), the vendored assets/mermaid library evaluated in its blank page, then renderJS — the
// render plus the two passes flutter_svg needs (the theme <style> resolved onto the elements as
// presentation attributes, and node labels flattened to absolutely positioned text).
package mermaid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	asset "github.com/Ppvnx/StackBoard_Server/assets/mermaid"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/ssobrowser"
)

const (
	cacheMax      = 200
	renderTimeout = 30 * time.Second
)

// SourceError is "the diagram itself is at fault" — a 400, its message forwarded.
type SourceError struct{ msg string }

func (e *SourceError) Error() string { return e.msg }

// Renderer renders and caches. Zero value: Chrome found where ssobrowser looks for it.
type Renderer struct {
	// Chrome is the browser binary; "" = ssobrowser.FindChrome(ssobrowser.ChromePaths).
	Chrome string

	mu    sync.Mutex
	cache map[string]string
	order []string
}

// Key is mermaidCacheKey.
func Key(source string) string {
	h := sha256.Sum256([]byte(source))
	return hex.EncodeToString(h[:])
}

// renderJS is called with the source and answers {svg} or {source: <parse error>}; a throw is a
// renderer fault. theme dark: the only client is the dark Flutter app. strict: DOMPurify over the
// output. htmlLabels off everywhere (each diagram reads its own): HTML labels are a <foreignObject>.
// The cascade is source order then an element's own style="" — not specificity; mermaid's theme
// sheet is one flat block of like-specific rules. Arrowhead <marker>s stay: flutter_svg ignores them.
const renderJS = `async (src) => {
  mermaid.initialize({startOnLoad: false, theme: "dark", securityLevel: "strict", htmlLabels: false,
    flowchart: {htmlLabels: false}, class: {htmlLabels: false}, logLevel: "error"});
  try { await mermaid.parse(src); } catch (e) { return {source: String(e?.message ?? e)}; }
  const {svg} = await mermaid.render("stackboard-mermaid", src);
  if (/<foreignObject/i.test(svg)) throw new Error("the diagram rendered HTML labels, which the client cannot draw");
  const root = document.body.appendChild(new DOMParser().parseFromString(svg, "image/svg+xml").documentElement);
  const props = ["fill", "fill-opacity", "stroke", "stroke-width", "stroke-dasharray", "stroke-linecap", "stroke-linejoin",
    "stroke-opacity", "opacity", "color", "font-family", "font-size", "font-weight", "font-style", "text-anchor", "dominant-baseline"];
  const paint = (el, st) => { for (const p of props) { const v = st.getPropertyValue(p); if (v) el.setAttribute(p, v); } };
  const styles = [...root.querySelectorAll("style")];
  for (const s of styles) for (const rule of s.sheet?.cssRules ?? []) {
    if (!rule.selectorText) continue;
    let hits = [];
    try { hits = document.querySelectorAll(rule.selectorText); } catch {}
    for (const el of hits) if (root.contains(el)) paint(el, rule.style);
  }
  for (const el of root.querySelectorAll("[style]")) paint(el, el.style);
  styles.forEach((s) => s.remove());
  // One <text> per node label, one <tspan> per wrapped line, in user units at absolute x/y: flutter_svg
  // resolves neither mermaid's em offsets nor its per-word tspans. A node is centred on its accumulated
  // translate; baselines sit ~0.34em below each line's middle (flutter_svg ignores dominant-baseline).
  const NS = "http://www.w3.org/2000/svg";
  const shift = (el) => { const m = /translate\(\s*(-?[\d.]+)(?:\s*[ ,]\s*(-?[\d.]+))?/.exec(el.getAttribute?.("transform") || ""); return m ? [+m[1], +(m[2] || 0)] : [0, 0]; };
  const overlay = document.createElementNS(NS, "g");
  overlay.setAttribute("class", "fl-node-labels");
  for (const node of root.querySelectorAll(".node")) {
    const text = node.querySelector("text");
    if (!text) continue;
    const rows = [...text.children].filter((c) => c.localName === "tspan");
    const lines = (rows.length ? rows.map((r) => r.textContent) : [text.textContent]).map((t) => (t || "").replace(/\s+/g, " ").trim()).filter(Boolean);
    if (!lines.length) continue;
    let cx = 0, cy = 0;
    for (let el = node; el && el !== root.parentNode; el = el.parentNode) { const [x, y] = shift(el); cx += x; cy += y; }
    const size = parseFloat(text.getAttribute("font-size")) || 16, lineH = size * 1.2;
    const y0 = cy - ((lines.length - 1) * lineH) / 2 + size * 0.34;
    const out = overlay.appendChild(document.createElementNS(NS, "text"));
    out.setAttribute("x", cx);
    out.setAttribute("text-anchor", "middle");
    for (const p of ["fill", "font-family", "font-size", "font-weight", "font-style"]) { const v = text.getAttribute(p); if (v) out.setAttribute(p, v); }
    lines.forEach((line, i) => {
      const t = out.appendChild(document.createElementNS(NS, "tspan"));
      t.setAttribute("x", cx);
      t.setAttribute("y", y0 + i * lineH);
      t.textContent = line;
    });
    text.remove();
  }
  if (overlay.childNodes.length) root.appendChild(overlay);
  return {svg: new XMLSerializer().serializeToString(root)};
}`

// render is one diagram in a fresh headless Chrome.
func (r *Renderer) render(ctx context.Context, source string) (string, error) {
	if strings.TrimSpace(source) == "" {
		return "", &SourceError{"source is empty"}
	}
	chrome := r.Chrome
	if chrome == "" {
		chrome = ssobrowser.FindChrome(ssobrowser.ChromePaths)
	}
	if chrome == "" {
		return "", errors.New("the mermaid renderer is unavailable: no Chrome/Chromium found")
	}
	ctx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()
	src, _ := json.Marshal(source)
	raw, err := ssobrowser.RunHeadless(ctx, chrome, asset.Library, "("+renderJS+")("+string(src)+")")
	if errors.Is(err, context.DeadlineExceeded) {
		return "", &SourceError{"rendering the diagram timed out"}
	}
	var out struct {
		SVG    *string `json:"svg"`
		Source *string `json:"source"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	switch {
	case err != nil:
		// Details go to the log, never the client: they can name host paths.
		log.Printf("[mermaid] renderer fault: %v", err)
		return "", errors.New("the mermaid renderer failed")
	case out.SVG != nil:
		return *out.SVG, nil
	case out.Source != nil && *out.Source != "":
		return "", &SourceError{*out.Source}
	case out.Source != nil:
		return "", &SourceError{"the diagram could not be rendered"}
	}
	log.Printf("[mermaid] renderer gave no answer: %s", raw)
	return "", errors.New("the mermaid renderer failed")
}

// Render is renderMermaid: a repeat of a source is served from cache (cached=true).
func (r *Renderer) Render(ctx context.Context, source string) (svg string, cached bool, err error) {
	key := Key(source)
	r.mu.Lock()
	if hit, ok := r.cache[key]; ok {
		r.mu.Unlock()
		return hit, true, nil
	}
	r.mu.Unlock()
	svg, err = r.render(ctx, source)
	if err != nil {
		return "", false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = map[string]string{}
	}
	if _, ok := r.cache[key]; !ok {
		if len(r.order) >= cacheMax { // ponytail: FIFO with a cap, not an LRU — as TS
			delete(r.cache, r.order[0])
			r.order = r.order[1:]
		}
		r.order = append(r.order, key)
	}
	r.cache[key] = svg
	return svg, false, nil
}

// Register mounts POST /api/v2/mermaid.
func Register(mux *http.ServeMux, r *Renderer) {
	mux.HandleFunc("POST /api/v2/mermaid", api.Handle(func(req *http.Request) (any, error) {
		var body struct {
			Source string `json:"source"`
		}
		if err := api.ReadJSON(req, &body); err != nil {
			return nil, err
		}
		svg, cached, err := r.Render(req.Context(), body.Source)
		var se *SourceError
		if errors.As(err, &se) {
			return nil, api.Invalid(se.msg, nil)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"svg": svg, "cached": cached}, nil
	}))
}
