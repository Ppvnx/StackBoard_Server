package status

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/ext"
	"github.com/Ppvnx/StackBoard_Server/internal/notify"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// builtinIDs are the builtin probes, in the order the Status panel lists them (verbatim).
var builtinIDs = []string{"jira", "gh", "slack", "aws", "claude", "oneshot", "git", "langfuse", "grafana", "colab",
	"google-flow", "claude-platform", "stackboard-mcp"}

// ExtProbe is a live installed extension's probe, id `<extension>:<probe>`.
type ExtProbe struct {
	ID  string
	Run Probe
}

// Service owns the cached round.
type Service struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	// Exe is the stackboard binary the stackboard-mcp probe spawns (`<Exe> mcp agent-state`); "" = this one.
	Exe string
	// Probes are builtin probes another package answers: langfuse, grafana, claude-platform (this
	// subsystem's), colab and google-flow (the google key's). A missing one is not run.
	Probes map[string]Probe
	// ExtensionChecks are the live installed extensions' probes (the extension registry); nil = none.
	ExtensionChecks func() []ExtProbe

	mu       sync.Mutex
	inflight map[string]*call
	at       int64 // ms; 0 = never
	items    []Item
}

type call struct {
	done chan struct{}
	c    Check
}

// Item is one cached verdict (statusCheckSchema).
type Item struct {
	ID     string  `json:"id"`
	OK     bool    `json:"ok"`
	Detail string  `json:"detail"`
	Hint   *string `json:"hint"`
}

func (s *Service) settings() settings.Settings {
	if s.Settings == nil {
		return settings.Settings{}
	}
	return s.Settings()
}

func (s *Service) agents() *agents.Settings {
	as, err := agents.ParseSettings(settings.Stringify(s.settings().Doc(), ""))
	if err != nil || as == nil {
		return &agents.Settings{}
	}
	return as
}

// checkEnabled is checkEnabled(id): off only while the bundled extension owning the probe
// (`owns.checks`) is off; an unowned probe always runs.
func (s *Service) checkEnabled(id string) bool { return ext.OwnedEnabled("checks", id) }

// harnessChecksInUse are the harness probes the panel lists: an ENABLED harness in use — the default
// launcher's or an interactive role's.
func (s *Service) harnessChecksInUse() []string {
	as := s.agents()
	used := map[string]bool{}
	for _, n := range []string{as.DefaultLauncher, as.LauncherRoles["interactive_medium"], as.LauncherRoles["interactive_hard"]} {
		used[agents.LauncherKind(as.ResolveLauncher(n).Type)] = true
	}
	var out []string
	for _, k := range []string{"codex", "agy", "pi", "cursor", "opencode"} {
		if used[k] && as.HarnessEnabled(k) && s.checkEnabled(k) {
			out = append(out, k)
		}
	}
	return out
}

// CheckIDs is checkIds: the builtins this install runs, the harness CLIs in use, every live extension probe.
func (s *Service) CheckIDs() []string {
	var out []string
	for _, id := range builtinIDs {
		if s.checkEnabled(id) {
			out = append(out, id)
		}
	}
	out = append(out, s.harnessChecksInUse()...)
	if runtime.GOOS == "darwin" && s.bbotOn() {
		out = append(out, "open-computer-use")
	}
	if s.ExtensionChecks != nil {
		for _, p := range s.ExtensionChecks() {
			out = append(out, p.ID)
		}
	}
	return out
}

// probeFor is a probe by id; nil when withdrawn (a disabled extension's probe NEVER runs) or unknown.
func (s *Service) probeFor(id string) Probe {
	if !s.checkEnabled(id) {
		return nil
	}
	switch id {
	case "jira":
		return s.jira
	case "gh":
		return s.gh
	case "slack":
		return s.slack
	case "aws":
		return s.aws
	case "claude":
		return s.claude
	case "codex", "agy", "pi", "cursor", "opencode":
		return s.harnessCli(id)
	case "oneshot":
		return s.oneshot
	case "git":
		return s.git
	case "stackboard-mcp":
		return s.stackboardMcp
	case "open-computer-use":
		return s.computerUse
	}
	if p := s.Probes[id]; p != nil {
		return p
	}
	if s.ExtensionChecks != nil {
		for _, p := range s.ExtensionChecks() {
			if p.ID == id {
				return bounded(id, p.Run)
			}
		}
	}
	return nil
}

// bounded gives an extension probe the builtins' 8 s bound (TS has none; a hung probe would hold the round).
func bounded(id string, p Probe) Probe {
	return func(ctx context.Context) Check {
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		ch := make(chan Check, 1)
		go func() { ch <- p(ctx) }()
		select {
		case c := <-ch:
			return c
		case <-ctx.Done():
			return Check{ID: id, Label: id, Detail: fmt.Sprintf("no answer in %ds", int(probeTimeout/time.Second))}
		}
	}
}

// Run is runStatusChecks: the named probes, each coalesced with one already in flight.
func (s *Service) Run(ctx context.Context, ids []string) []Check {
	var calls []*call
	for _, id := range ids {
		p := s.probeFor(id)
		if p == nil {
			continue
		}
		s.mu.Lock()
		if s.inflight == nil {
			s.inflight = map[string]*call{}
		}
		c, running := s.inflight[id]
		if !running {
			c = &call{done: make(chan struct{})}
			s.inflight[id] = c
			go func(id string) {
				c.c = p(context.WithoutCancel(ctx))
				s.mu.Lock()
				delete(s.inflight, id)
				s.mu.Unlock()
				close(c.done)
			}(id)
		}
		s.mu.Unlock()
		calls = append(calls, c)
	}
	out := make([]Check, 0, len(calls))
	for _, c := range calls {
		<-c.done
		out = append(out, c.c)
	}
	return out
}

// Flipped is flippedChecks: a verdict never probed before, or whose ok changed (a moved detail is not).
func Flipped(previous map[string]bool, next []Check) []bus.StatusChangedPayload {
	var out []bus.StatusChangedPayload
	for _, c := range next {
		if ok, seen := previous[c.ID]; !seen || ok != c.OK {
			out = append(out, bus.StatusChangedPayload{ID: c.ID, OK: c.OK})
		}
	}
	return out
}

// Refresh is refreshStatusChecks: probe, MERGE into the cached round (every verdict ever probed — the
// checkIds filter is the read's), announce what flipped.
func (s *Service) Refresh(ctx context.Context, ids []string) []Check {
	checks := s.Run(ctx, ids)
	s.mu.Lock()
	prev := map[string]bool{}
	for _, it := range s.items {
		prev[it.ID] = it.OK
	}
	flipped := Flipped(prev, checks)
	for _, c := range checks {
		it := Item{ID: c.ID, OK: c.OK, Detail: c.Detail}
		if c.Hint != "" {
			h := c.Hint
			it.Hint = &h
		}
		replaced := false
		for i := range s.items {
			if s.items[i].ID == c.ID {
				s.items[i], replaced = it, true
				break
			}
		}
		if !replaced {
			s.items = append(s.items, it)
		}
	}
	s.at = time.Now().UnixMilli()
	s.mu.Unlock()
	b := s.Bus
	if b == nil {
		b = bus.Default
	}
	for _, f := range flipped {
		b.Emit(bus.StatusChanged, f)
	}
	return checks
}

// Cached is cachedCheck: the last verdict for one probe; nil if it has not run.
func (s *Service) Cached(id string) *Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == id {
			c := it
			return &c
		}
	}
	return nil
}

// Register mounts GET /api/v2/status?refresh=: a plain read never probes; `1` probes every checkId,
// `a,b` those ids. The answer is the WHOLE round, ids = checkIds ∪ probed now.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/status", api.Handle(func(r *http.Request) (any, error) {
		var probed []Check
		if refresh := r.URL.Query().Get("refresh"); refresh != "" {
			ids := s.CheckIDs()
			if refresh != "1" {
				ids = nil
				for _, id := range strings.Split(refresh, ",") {
					ids = append(ids, strings.TrimSpace(id))
				}
			}
			probed = s.Refresh(r.Context(), ids)
		}
		ids := s.CheckIDs()
		for _, c := range probed {
			ids = append(ids, c.ID)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		out := struct {
			CheckedAt *int64 `json:"checked_at"`
			Items     []Item `json:"items"`
		}{Items: []Item{}}
		if s.at != 0 {
			at := s.at
			out.CheckedAt = &at
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			for _, it := range s.items {
				if it.ID == id {
					out.Items = append(out.Items, it)
					break
				}
			}
		}
		return out, nil
	}))
}

const mcpHead = "StackBoard MCP server won't start"

// McpHealth is builtin:mcp-health: probe stackboard-mcp into the round, and keep ONE standing
// session_crashed notification while it is broken (cleared the moment it starts).
func (s *Service) McpHealth(ctx context.Context, logf func(string)) error {
	checks := s.Refresh(ctx, []string{"stackboard-mcp"})
	if len(checks) == 0 {
		return nil
	}
	c := checks[0]
	if c.OK {
		logf(c.Detail)
		notify.Create(ctx, notify.Opts{Category: "session_crashed", Once: mcpHead, ClearOnce: true})
		return nil
	}
	hint, withHint := c.Detail, c.Detail
	if c.Hint != "" {
		hint, withHint = c.Hint, c.Detail+" — "+c.Hint
	}
	logf("MCP SERVER BROKEN — " + withHint)
	notify.Create(ctx, notify.Opts{Category: "session_crashed", Once: mcpHead,
		Title: mcpHead + " — every session has lost its StackBoard tools (mark_*, pr, slack_post, jira_propose), " +
			"so no card can advance itself. " + hint,
		FixTitle: "Get the StackBoard MCP server starting again",
		Body: withHint + ". Until it starts, every session is " +
			"missing its StackBoard tools (mark_*, pr, slack_post, jira_propose), so no card can move " +
			"itself on. This closes on its own once the server starts."})
	return nil
}

// bbotOn: BBot Chat is switched on on the Agents page — only then does its computer use need granting.
func (s *Service) bbotOn() bool {
	for _, a := range agents.ResolveAgents(s.agents()) {
		if a.Builtin == "bbot" {
			return a.Enabled
		}
	}
	return false
}

const ocuHead = "BBot can't use this Mac's screen"

// ComputerUse is builtin:computer-use: probe open-computer-use into the round, and keep ONE standing
// Action Item while macOS has not granted it Accessibility + Screen Recording (closed the moment it
// has, or once BBot is off). Granting is the user's — no process can do it for them.
func (s *Service) ComputerUse(ctx context.Context, logf func(string)) error {
	gone := notify.Opts{Category: "extension_setup", Once: ocuHead, ClearOnce: true}
	if !slices.Contains(s.CheckIDs(), "open-computer-use") {
		notify.Create(ctx, gone)
		return nil
	}
	checks := s.Refresh(ctx, []string{"open-computer-use"})
	if len(checks) == 0 {
		return nil
	}
	c := checks[0]
	logf(c.Detail)
	if c.OK {
		notify.Create(ctx, gone)
		return nil
	}
	notify.Create(ctx, notify.Opts{Category: "extension_setup", Once: ocuHead,
		Title:    ocuHead + " — " + c.Detail,
		FixTitle: "Let BBot see and control this Mac",
		Body: c.Detail + ". " + c.Hint + " Until then BBot's computer use fails, and BBot ▸ Screen shows nothing " +
			"it did. This closes on its own once both are granted."})
	return nil
}
