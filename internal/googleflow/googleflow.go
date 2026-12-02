// Package googleflow is the bundled `google-flow` extension (lib/google_flow.ts): Google Flow's image
// generation for every agent session, through gflow-cli — an UNOFFICIAL CLI that drives Flow's own
// page in a Chrome window on this machine. Images spend no Flow credits (a daily image quota), which
// is why the agent tool makes images and nothing else.
//
// Four seams, all following the switch: the setup step's Sign in (Login), the `google-flow` probe
// (Probe), the generate_image tool's host half (POST /api/v2/google-flow/images) and the sidebar's
// credit balance (Credits, read by the usage snapshot).
package googleflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/runs"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	loginTimeout    = 5 * time.Minute // a human signing in
	generateTimeout = 4 * time.Minute // one image measured ~57 s, Chrome launch included
	creditsTimeout  = 45 * time.Second
	maxOutput       = 8 << 20
)

// Outcome is the setup step's answer.
type Outcome struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Check is the `google-flow` probe's verdict.
type Check struct {
	ID, Label string
	OK        bool
	Detail    string
	Hint      string
}

// Credits is Flow's balance and when it was read (ms).
type Credits struct {
	Credits float64
	At      int64
}

// Service is the extension's host half.
type Service struct {
	Settings func() settings.Settings
	Runs     *runs.Store
	// ShareFile is shareReviewFile (Tools › Files): the image a run made, linked for review. A share
	// failure never fails the tool. nil: not shared.
	ShareFile func(path, note string, taskID *int64) error

	gen      sync.Mutex // ONE generation at a time, host-wide: every run drives the same profile
	credMu   sync.Mutex
	inflight chan struct{}
	lastRead creditsJSON
}

// run executes argv with a timeout and an output cap, answering stdout, stderr and the error.
func run(ctx context.Context, timeout time.Duration, env []string, name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	var out, errb capped
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

// capped is a writer that keeps at most maxOutput bytes (execFile's maxBuffer).
type capped struct{ bytes.Buffer }

func (c *capped) Write(p []byte) (int, error) {
	if room := maxOutput - c.Len(); room > 0 {
		if len(p) > room {
			c.Buffer.Write(p[:room])
		} else {
			c.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// Bin is gflowBin: gflow's absolute path, or "" when it is not installed. STACKBOARD_GFLOW pins it
// (the test host points it at nothing, so no test can open a browser); otherwise the LOGIN shell's
// PATH — `uv tool install` puts it in ~/.local/bin, which a host launched from the .app lacks.
func Bin(ctx context.Context) string {
	if pinned := strings.TrimSpace(os.Getenv("STACKBOARD_GFLOW")); pinned != "" {
		if _, err := os.Stat(pinned); err == nil {
			return pinned
		}
		return ""
	}
	which := "command -v gflow"
	if runtime.GOOS == "windows" {
		which = "(Get-Command gflow).Source"
	}
	sh, args := platform.LoginShellRun(runtime.GOOS, which, platform.EnvMap())
	out, _, err := run(ctx, 30*time.Second, nil, sh, args...)
	if err != nil {
		return ""
	}
	lines := regexp.MustCompile(`\r?\n`).Split(strings.TrimSpace(out), -1)
	return lines[len(lines)-1]
}

// lastLine is the human-readable line of gflow's output: gflow logs JSON lines, the rest is ours.
func lastLine(s string) string {
	last := ""
	for _, l := range regexp.MustCompile(`\r?\n`).Split(s, -1) {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "{") {
			last = l
		}
	}
	return sliceUTF16(last, 300)
}

// Login is loginGoogleFlow — the setup step: install gflow-cli when missing (never when pinned), then
// `gflow auth login`, which opens Chrome on Google's sign-in and returns once the session is saved.
func (s *Service) Login(ctx context.Context) Outcome {
	bin := Bin(ctx)
	if bin == "" && os.Getenv("STACKBOARD_GFLOW") == "" {
		sh, args := platform.LoginShellRun(runtime.GOOS, "uv tool install gflow-cli", platform.EnvMap())
		if _, stderr, err := run(ctx, loginTimeout, nil, sh, args...); err != nil {
			why := lastLine(stderr)
			if why == "" {
				why = err.Error()
			}
			return Outcome{false, sliceUTF16("gflow-cli is not installed, and installing it with uv failed: "+why, 400)}
		}
		bin = Bin(ctx)
	}
	if bin == "" {
		return Outcome{false, "gflow-cli is not installed"}
	}
	stdout, stderr, err := run(ctx, loginTimeout, nil, bin, "auth", "login", "--browser", "chrome")
	if err != nil {
		for _, d := range []string{lastLine(stdout), lastLine(stderr), sliceUTF16(err.Error(), 300)} {
			if d != "" {
				return Outcome{false, d}
			}
		}
	}
	if d := lastLine(stdout); d != "" {
		return Outcome{true, d}
	}
	return Outcome{true, "signed in"}
}

type creditsJSON struct {
	Status  string  `json:"status"`
	Email   *string `json:"email"`
	Credits any     `json:"credits"`
	Error   *struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
	} `json:"error"`
}

func failed(title string) creditsJSON {
	c := creditsJSON{}
	c.Error = &struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}{Title: title}
	return c
}

// readCredits is `gflow credits user --json`: Flow's balance off the wire with the saved session —
// no browser, ~8 s, spends nothing (GFLOW_CLI_HEADLESS keeps a refused session from opening a
// window on every tick). A failed read still prints its JSON.
func readCredits(ctx context.Context, bin string) creditsJSON {
	env := append(os.Environ(), "GFLOW_CLI_HEADLESS=1", "GFLOW_CLI_UPDATE_CHECK=0")
	out, stderr, err := run(ctx, creditsTimeout, env, bin, "credits", "user", "--json")
	if err != nil && strings.TrimSpace(out) == "" {
		why := lastLine(stderr)
		if why == "" {
			why = sliceUTF16(err.Error(), 300)
		}
		return failed(why)
	}
	var c creditsJSON
	if json.Unmarshal([]byte(out), &c) != nil {
		why := lastLine(out)
		if why == "" {
			why = "gflow answered nothing readable"
		}
		return failed(why)
	}
	return c
}

// sharedCredits coalesces the probe and the balance into ONE read: two gflow processes on one
// profile fail each other with "Profile locked".
func (s *Service) sharedCredits(ctx context.Context, bin string) creditsJSON {
	s.credMu.Lock()
	if wait := s.inflight; wait != nil {
		s.credMu.Unlock()
		<-wait
		s.credMu.Lock()
		defer s.credMu.Unlock()
		return s.lastRead
	}
	done := make(chan struct{})
	s.inflight = done
	s.credMu.Unlock()
	c := readCredits(ctx, bin)
	s.credMu.Lock()
	s.lastRead, s.inflight = c, nil
	close(done)
	s.credMu.Unlock()
	return c
}

func failure(c creditsJSON) string {
	if c.Error != nil {
		var parts []string
		for _, p := range []string{c.Error.Title, c.Error.Detail} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, ": ")
		}
	}
	return "not signed in"
}

// Probe is checkGoogleFlow: the credit read doubles as the session check.
func (s *Service) Probe(ctx context.Context) Check {
	c := Check{ID: "google-flow", Label: "Google Flow", Hint: "Press Sign in on the Google Flow card (Extensions)."}
	bin := Bin(ctx)
	if bin == "" {
		c.Detail = "gflow-cli not installed"
		return c
	}
	d := s.sharedCredits(ctx, bin)
	if d.Status != "ok" {
		c.Detail = failure(d)
		return c
	}
	c.OK, c.Detail = true, "signed in"
	if d.Email != nil && *d.Email != "" {
		c.Detail = "signed in as " + *d.Email
	}
	return c
}

// Credits is flowCredits: the balance, or nil while the extension is off, gflow is missing or the
// read fails (the rail's row simply goes until the next good read).
func (s *Service) Credits(ctx context.Context) *Credits {
	if !s.Settings().ExtensionEnabled("google-flow") {
		return nil
	}
	bin := Bin(ctx)
	if bin == "" {
		return nil
	}
	d := s.sharedCredits(ctx, bin)
	if n, ok := d.Credits.(float64); ok && d.Status == "ok" {
		return &Credits{Credits: n, At: time.Now().UnixMilli()}
	}
	log.Printf("[google-flow] credits read: %s", failure(d))
	return nil
}

// ImageRequest is the generate_image tool's body.
type ImageRequest struct {
	Prompt string  `json:"prompt"`
	Path   *string `json:"path"`
	Aspect *string `json:"aspect"`
	Model  *string `json:"model"`
	Cwd    string  `json:"cwd"`
}

// ImageResult is its answer; Path is what landed (a .png asked for can arrive as .jpg).
type ImageResult struct {
	OK     bool    `json:"ok"`
	Path   *string `json:"path"`
	Detail string  `json:"detail"`
}

// resolvePath is path.resolve(cwd, p).
func resolvePath(cwd, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	abs, err := filepath.Abs(filepath.Join(cwd, p))
	if err != nil {
		return filepath.Join(cwd, p)
	}
	return abs
}

// Generate is generateFlowImage: one image, saved where the agent asked (relative to its cwd), made
// one at a time; `--` precedes the prompt so one starting with "-" is still a prompt.
func (s *Service) Generate(ctx context.Context, req ImageRequest) ImageResult {
	bin := Bin(ctx)
	if bin == "" {
		return ImageResult{Detail: "gflow-cli is not installed — press Sign in on the Google Flow card"}
	}
	name := ""
	if req.Path != nil {
		name = strings.TrimSpace(*req.Path)
	}
	if name == "" {
		name = "flow-image-" + strconv.FormatInt(time.Now().UnixMilli(), 10) + ".png"
	}
	aspect := "1:1"
	if req.Aspect != nil {
		aspect = *req.Aspect
	}
	args := []string{"image", "t2i", "--aspect", aspect, "--out-file", resolvePath(req.Cwd, name), "--json"}
	if req.Model != nil && *req.Model != "" {
		args = append(args, "--model", *req.Model)
	}
	args = append(args, "--", req.Prompt)
	s.gen.Lock()
	stdout, stderr, err := run(ctx, generateTimeout, nil, bin, args...)
	s.gen.Unlock()
	if err != nil && strings.TrimSpace(stdout) == "" {
		why := lastLine(stderr)
		if why == "" {
			why = sliceUTF16(err.Error(), 300)
		}
		return ImageResult{Detail: why}
	}
	var data struct {
		Status string `json:"status"`
		Images []struct {
			LocalPath  string `json:"local_path"`
			Dimensions *struct {
				Width, Height float64
			} `json:"dimensions"`
		} `json:"images"`
		Error *struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(stdout), &data) != nil {
		why := lastLine(stdout)
		if why == "" {
			why = "gflow answered nothing readable"
		}
		return ImageResult{Detail: why}
	}
	if data.Status != "ok" || len(data.Images) == 0 || data.Images[0].LocalPath == "" {
		why := "no image came back"
		if data.Error != nil {
			var parts []string
			for _, p := range []string{data.Error.Title, data.Error.Detail} {
				if p != "" {
					parts = append(parts, p)
				}
			}
			if len(parts) > 0 {
				why = strings.Join(parts, ": ")
			}
		}
		return ImageResult{Detail: why}
	}
	img := data.Images[0]
	detail := "saved"
	if d := img.Dimensions; d != nil && d.Width != 0 && d.Height != 0 {
		detail = fmt.Sprintf("%v×%v", d.Width, d.Height)
	}
	return ImageResult{OK: true, Path: &img.LocalPath, Detail: detail}
}

var digits = regexp.MustCompile(`^\d+$`)

// Register mounts the extension's two routes.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("POST /api/v2/google-flow/login", api.Handle(func(r *http.Request) (any, error) {
		return s.Login(r.Context()), nil
	}))
	mux.HandleFunc("POST /api/v2/google-flow/images", api.Handle(func(r *http.Request) (any, error) {
		var body ImageRequest
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		if !s.Settings().ExtensionEnabled("google-flow") {
			return ImageResult{Detail: "the Google Flow extension is off — turn it on under Extensions"}, nil
		}
		out := s.Generate(r.Context(), body)
		if out.OK && out.Path != nil && s.ShareFile != nil {
			var taskID *int64
			if run := r.URL.Query().Get("run"); digits.MatchString(run) && s.Runs != nil {
				id, _ := strconv.ParseInt(run, 10, 64)
				if rr, err := s.Runs.Get(id); err == nil && rr != nil {
					taskID = &rr.TaskID
				}
			}
			if err := s.ShareFile(*out.Path, body.Prompt, taskID); err != nil {
				log.Printf("[google-flow] could not link %s for review: %v", *out.Path, err) // the image landed
			}
		}
		return out, nil
	}))
}

// sliceUTF16 is s.slice(0, n) in UTF-16 code units.
func sliceUTF16(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n]))
}
