// Package mermaid is lib/mermaid.ts + POST /api/v2/mermaid: Mermaid source → pure SVG (no
// <foreignObject>, which flutter_svg cannot draw), rendered in a Node child process running the
// embedded assets/mermaid sidecar, memoised on sha256(source) (FIFO-evicted at 200).
//
// The sidecar's two npm dependencies live next to it. Where it runs, first hit wins:
//   - $STACKBOARD_MERMAID_DIR, a directory holding mermaid-render.mjs and its node_modules;
//   - <install root>/assets/mermaid, when staged there with node_modules (the bundle);
//   - a per-version directory under the user cache dir, written from the embedded copy, whose
//     node_modules are installed from the embedded lockfile (`npm ci`) the first time it renders.
package mermaid

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	asset "github.com/Ppvnx/StackBoard_Server/assets/mermaid"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
)

const (
	cacheMax      = 200
	renderTimeout = 30 * time.Second
	installTimout = 5 * time.Minute
)

// SourceError is "the diagram itself is at fault" — a 400, its message forwarded.
type SourceError struct{ msg string }

func (e *SourceError) Error() string { return e.msg }

// Renderer renders and caches. Zero value: the sidecar located as the package doc says.
type Renderer struct {
	// Dir holds mermaid-render.mjs and its node_modules; "" = locate it.
	Dir string
	// Node is the node binary; "" = $STACKBOARD_NODE, else node on PATH.
	Node string

	mu    sync.Mutex
	cache map[string]string
	order []string

	setup    sync.Mutex
	located  string
	setupErr error
}

// Key is mermaidCacheKey.
func Key(source string) string {
	h := sha256.Sum256([]byte(source))
	return hex.EncodeToString(h[:])
}

func hasDeps(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "node_modules", "mermaid", "package.json"))
	return err == nil
}

func (r *Renderer) node() string {
	if r.Node != "" {
		return r.Node
	}
	if n := os.Getenv("STACKBOARD_NODE"); n != "" {
		return n
	}
	if n, err := exec.LookPath("node"); err == nil {
		return n
	}
	return "node"
}

// dir locates (and on first use prepares) the sidecar directory.
func (r *Renderer) dir() (string, error) {
	if r.Dir != "" {
		return r.Dir, nil
	}
	r.setup.Lock()
	defer r.setup.Unlock()
	if r.located != "" {
		return r.located, nil
	}
	if d := os.Getenv("STACKBOARD_MERMAID_DIR"); d != "" {
		r.located = d
		return d, nil
	}
	if d := filepath.Join(paths.Root(), "assets", "mermaid"); hasDeps(d) {
		r.located = d
		return d, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	h := sha256.New()
	h.Write(asset.Script)
	h.Write(asset.PackageLock)
	d := filepath.Join(base, "stackboard", "mermaid-"+hex.EncodeToString(h.Sum(nil))[:12])
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", err
	}
	for name, b := range map[string][]byte{"mermaid-render.mjs": asset.Script, "package.json": asset.PackageJSON, "package-lock.json": asset.PackageLock} {
		if err := os.WriteFile(filepath.Join(d, name), b, 0o644); err != nil {
			return "", err
		}
	}
	if !hasDeps(d) {
		if r.setupErr != nil {
			return "", r.setupErr // one install attempt per process
		}
		ctx, cancel := context.WithTimeout(context.Background(), installTimout)
		defer cancel()
		npm := filepath.Join(filepath.Dir(r.node()), "npm")
		if _, err := os.Stat(npm); err != nil {
			npm = "npm"
		}
		log.Printf("[mermaid] installing the renderer's dependencies into %s", d)
		cmd := exec.CommandContext(ctx, npm, "ci", "--omit=dev", "--no-audit", "--no-fund", "--ignore-scripts")
		cmd.Dir = d
		if out, err := cmd.CombinedOutput(); err != nil {
			r.setupErr = fmt.Errorf("npm ci: %v: %s", err, tail(out, 2000))
			return "", r.setupErr
		}
	}
	r.located = d
	return d, nil
}

func tail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

// renderInChild runs the sidecar once: {"source"} on stdin, one JSON line on stdout.
func (r *Renderer) renderInChild(ctx context.Context, source string) (string, error) {
	dir, err := r.dir()
	if err != nil {
		log.Printf("[mermaid] renderer unavailable: %v", err)
		return "", errors.New("the mermaid renderer failed to start")
	}
	ctx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()
	in, _ := json.Marshal(map[string]string{"source": source})
	cmd := exec.CommandContext(ctx, r.node(), filepath.Join(dir, "mermaid-render.mjs"))
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(in)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return "", &SourceError{"rendering the diagram timed out"}
	}
	var payload struct {
		OK      bool   `json:"ok"`
		Kind    string `json:"kind"`
		SVG     any    `json:"svg"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
		// No answer at all: a server fault; stderr is the only clue and goes to the log, never the client.
		log.Printf("[mermaid] renderer produced no answer (%v): %s", runErr, tail(stderr.Bytes(), 2000))
		return "", errors.New("the mermaid renderer failed to start")
	}
	if svg, ok := payload.SVG.(string); payload.OK && ok {
		return svg, nil
	}
	if payload.Kind == "source" {
		msg := payload.Message
		if msg == "" {
			msg = "the diagram could not be rendered"
		}
		return "", &SourceError{msg}
	}
	log.Printf("[mermaid] renderer fault: %s %s", payload.Message, tail(stderr.Bytes(), 2000))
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
	svg, err = r.renderInChild(ctx, source)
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
