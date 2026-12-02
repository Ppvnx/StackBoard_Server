package mermaid

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/ssobrowser"
)

func TestFaultsNeedNoBrowser(t *testing.T) {
	ctx := context.Background()
	var se *SourceError
	if _, _, err := (&Renderer{Chrome: "/nonexistent/chrome"}).Render(ctx, "  \n"); !errors.As(err, &se) || se.msg != "source is empty" {
		t.Fatalf("an empty source is the caller's fault: %v", err)
	}
	// A browser that cannot start is a server fault, and its message names no host path.
	if _, _, err := (&Renderer{Chrome: "/nonexistent/chrome"}).Render(ctx, "graph TD; A-->B"); err == nil || errors.As(err, &se) || strings.Contains(err.Error(), "/nonexistent") {
		t.Fatalf("a renderer fault is generic: %v", err)
	}
	saved := ssobrowser.ChromePaths
	ssobrowser.ChromePaths = nil
	defer func() { ssobrowser.ChromePaths = saved }()
	if _, _, err := (&Renderer{}).Render(ctx, "graph TD; A-->B"); err == nil || errors.As(err, &se) || !strings.Contains(err.Error(), "no Chrome") {
		t.Fatalf("no Chrome is a clear server fault: %v", err)
	}
}

func TestRenderInChrome(t *testing.T) {
	if ssobrowser.FindChrome(ssobrowser.ChromePaths) == "" {
		t.Skip("no Chrome/Chromium")
	}
	r := &Renderer{}
	ctx := context.Background()
	src := "graph TD\n  A[Start here] --> B{Is it a long label that wraps onto more lines}\n  B -->|yes| C[Done]\n  style C fill:#f9f"
	svg, cached, err := r.Render(ctx, src)
	if err != nil || cached {
		t.Fatal(cached, err)
	}
	for _, bad := range []string{"<style", "<foreignObject", "<br"} {
		if strings.Contains(svg, bad) {
			t.Errorf("the SVG still carries %s", bad)
		}
	}
	for _, want := range []string{`class="fl-node-labels"`, ">Start here</tspan>", ">Done</tspan>", `fill="`, `stroke="`} {
		if !strings.Contains(svg, want) {
			t.Errorf("the SVG lacks %s", want)
		}
	}
	if again, cached, _ := r.Render(ctx, src); !cached || again != svg {
		t.Fatal("a repeat is a cache hit")
	}
	var se *SourceError
	if _, _, err := r.Render(ctx, "graph TD\n  A --> --> B ]]"); !errors.As(err, &se) || se.msg == "" {
		t.Fatalf("a bad diagram is a source error: %v", err)
	}
}
