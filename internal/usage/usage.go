// Package usage is the usage snapshot behind GET /api/v2/status/usage (lib/usage_snapshot.ts): Claude
// seats (keychain / provider / remote-ssh OAuth tokens → Anthropic's OAuth usage + profile), LLM
// gateway virtual-key budgets, MiniMax token-plan windows, agy quota, the Google AI Studio gauge,
// Codex usage, Cursor plan usage, Colab / Google Flow balances and Claude Platform spend.
//
// ONE place reads upstream: Refresh, called by builtin:usage-refresh (every 10 min, never forced — the
// OAuth endpoint rate-limits per ACCOUNT) and ?refresh=1|force. Every other read serves the in-memory
// snapshot, which is also what waterfall failover reads (agents.SetSeatUsage). Every vendor timestamp
// is epoch ms here: no date string reaches the wire.
package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/bus"
	"github.com/Ppvnx/StackBoard_Server/internal/claudeplatform"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// Bucket is usageBucketSchema.
type Bucket struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	Utilization float64 `json:"utilization"`
	ResetsAt    *int64  `json:"resets_at"`
	Detail      *string `json:"detail"`
}

// Seat is seatUsageSchema.
type Seat struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Provider is the login the seat reads: its provider's short_name (nil: none set, or a remote host's
	// login). The usage rail titles a block "AGY (Alix)" with it, else by the seat's plan.
	Provider  *string  `json:"provider"`
	Tier      *string  `json:"tier"`
	Available bool     `json:"available"`
	Buckets   []Bucket `json:"buckets"`
	Reason    *string  `json:"reason"`
	// Aliases are the seat ids collapsed into this one (the same account behind another token), so
	// waterfall failover reading `provider:<id>` finds the keychain seat it was folded into.
	Aliases []string `json:"-"`
}

// Budget is bifrostBudgetSchema.
type Budget struct {
	ID           string  `json:"id"`
	MaxLimit     float64 `json:"max_limit"`
	CurrentUsage float64 `json:"current_usage"`
	ResetWindow  string  `json:"reset_window"`
	LastReset    *int64  `json:"last_reset"`
}

// Gateway is bifrostQuotaSchema: one LLM-gateway virtual key and its budgets.
type Gateway struct {
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	Launchers []string `json:"launchers"`
	Available bool     `json:"available"`
	IsActive  bool     `json:"is_active"`
	Budgets   []Budget `json:"budgets"`
	Reason    *string  `json:"reason"`
}

// Colab, Flow and Platform are the three balance blocks.
type Colab struct {
	ComputeUnits float64 `json:"compute_units"`
	FetchedAt    int64   `json:"fetched_at"`
}

type Flow struct {
	Credits   float64 `json:"credits"`
	FetchedAt int64   `json:"fetched_at"`
}

type Platform struct {
	SpentUSD  float64 `json:"spent_usd"`
	FetchedAt int64   `json:"fetched_at"`
}

// Snapshot is statusUsageSchema.
type Snapshot struct {
	SnapshotAt     *int64    `json:"snapshot_at"`
	Seats          []Seat    `json:"seats"`
	Bifrost        []Gateway `json:"bifrost"`
	Codex          *Codex    `json:"codex"`
	Minimax        []Seat    `json:"minimax"`
	Antigravity    []Seat    `json:"antigravity"`
	Gemini         []Seat    `json:"gemini"`
	Cursor         []Seat    `json:"cursor"`
	Colab          *Colab    `json:"colab"`
	GoogleFlow     *Flow     `json:"google_flow"`
	ClaudePlatform *Platform `json:"claude_platform"`
}

func empty() Snapshot {
	return Snapshot{Seats: []Seat{}, Bifrost: []Gateway{}, Minimax: []Seat{}, Antigravity: []Seat{}, Gemini: []Seat{}, Cursor: []Seat{}}
}

// Service holds the snapshot and every per-vendor cache.
type Service struct {
	DB       *sql.DB
	Bus      *bus.Bus
	Settings func() settings.Settings
	// Colab / GoogleFlow are the google key's balance reads (colabBalance, flowCredits); nil = none.
	Colab      func(ctx context.Context) *Colab
	GoogleFlow func(ctx context.Context) *Flow
	// GeminiCredits is googleai's credit read: AI Studio's GCP Credits dialog text; nil = none.
	GeminiCredits func(ctx context.Context) (string, error)
	// RemoteHosts are the distinct repo ssh_hosts (each a remote seat); nil = none.
	RemoteHosts func() []string
	// HTTP is the vendor client (tests point it at fakes); nil = http.DefaultClient.
	HTTP *http.Client

	mu   sync.Mutex
	snap *Snapshot
	// good is each seat's last SUCCESSFUL buckets (by id and alias), persisted at paths.SeatUsage: the
	// token caches die with the process, and "never read" right after a bounce would point every
	// waterfall back at a seat that was full a minute ago. Guarded by mu; nil until loaded.
	good map[string][]Bucket

	seats   seatCaches
	vendors vendorCaches
	codex   codexCaches
}

func (s *Service) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func (s *Service) bus() *bus.Bus {
	if s.Bus != nil {
		return s.Bus
	}
	return bus.Default
}

// Current is the snapshot as last built; nil before the first build.
func (s *Service) Current() *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// Refresh is refreshUsageSnapshot: rebuild from upstream, publish, emit usage.changed. force (a user's
// button, never the cron) drops the per-token seat cache first.
func (s *Service) Refresh(ctx context.Context, force bool) Snapshot {
	if force {
		s.seats.clear()
	}
	snap := s.compute(ctx)
	at := time.Now().UnixMilli()
	snap.SnapshotAt = &at
	s.mu.Lock()
	s.snap = &snap
	read := slices.Clone(snap.Seats) // Claude seats are all READ; an agy list also carries its failures
	for _, a := range snap.Antigravity {
		if a.Available {
			read = append(read, a)
		}
	}
	s.rememberSeats(read)
	s.mu.Unlock()
	s.bus().Emit(bus.UsageChanged, bus.Empty{})
	return snap
}

// loadGood reads the persisted readings once. Caller holds mu.
func (s *Service) loadGood() {
	if s.good != nil {
		return
	}
	s.good = map[string][]Bucket{}
	if b, err := os.ReadFile(paths.SeatUsage()); err == nil {
		_ = json.Unmarshal(b, &s.good)
	}
}

// rememberSeats records every seat the snapshot READ (it holds no other kind) and persists them. A seat
// missing from this snapshot keeps its last reading. Caller holds mu.
func (s *Service) rememberSeats(seats []Seat) {
	if len(seats) == 0 {
		return
	}
	s.loadGood()
	for _, seat := range seats {
		for _, id := range append([]string{seat.ID}, seat.Aliases...) {
			s.good[id] = seat.Buckets
		}
	}
	if b, err := json.Marshal(s.good); err == nil {
		_ = os.WriteFile(paths.SeatUsage(), b, 0o600)
	}
}

// view is the slice of settings the snapshot reads.
type view struct {
	Providers []viewProvider `json:"providers"`
	Codex     struct {
		Cost struct {
			Enabled *bool `json:"enabled"`
		} `json:"cost"`
	} `json:"codex"`
}

type viewProvider struct {
	ID        string            `json:"id"`
	Label     string            `json:"label"`
	ShortName string            `json:"short_name"`
	Type      string            `json:"type"`
	Env       map[string]string `json:"env"`
}

// name is what a seat calls this provider: its short name, nil without one (the rail then names the
// login by its plan, "Claude (Max)").
func (p viewProvider) name() *string {
	if p.ShortName == "" {
		return nil
	}
	n := p.ShortName
	return &n
}

// keychainClaude is the provider the keychain seat belongs to: the first Claude Code provider with no
// credential of its own (agents' launcherSeatID "default"); nil when every one carries a token or key.
func (v view) keychainClaude() *string {
	for _, p := range v.Providers {
		if p.Type == "claude-code" && p.Env["CLAUDE_CODE_OAUTH_TOKEN"] == "" && p.Env["ANTHROPIC_API_KEY"] == "" && p.Env["ANTHROPIC_AUTH_TOKEN"] == "" {
			return p.name()
		}
	}
	return nil
}

func (s *Service) view() (settings.Settings, view) {
	st := s.Settings()
	var v view
	_ = st.Decode(&v)
	return st, v
}

func (s *Service) compute(ctx context.Context) Snapshot {
	st, v := s.view()
	out := empty()
	var wg sync.WaitGroup
	run := func(fn func()) {
		wg.Add(1)
		go func() { defer wg.Done(); fn() }()
	}
	run(func() { out.Seats = s.claudeSeats(ctx, st, v) })
	run(func() { out.Bifrost = s.gateways(ctx, v) })
	run(func() { out.Minimax = s.minimax(ctx, v) })
	run(func() { out.Antigravity = s.antigravity(ctx, st, v) })
	run(func() { out.Gemini = s.geminiSeats(ctx) })
	run(func() { out.Codex = s.codexUsage(ctx, st, v) })
	run(func() { out.Cursor = s.cursorSeats(ctx, st) })
	run(func() {
		if s.Colab != nil {
			out.Colab = s.Colab(ctx)
		}
	})
	run(func() {
		if s.GoogleFlow != nil {
			out.GoogleFlow = s.GoogleFlow(ctx)
		}
	})
	run(func() {
		if p := claudeplatform.MonthSpend(ctx, st); p != nil {
			out.ClaudePlatform = &Platform{SpentUSD: p.USD, FetchedAt: p.At}
		}
	})
	wg.Wait()
	return out
}

// SeatUsage is the reader agents.SetSeatUsage installs: a seat's bucket utilizations from its last good
// reading (this process or a previous one); ok=false when that seat was NEVER read — ignorance, never
// exhaustion. A bucket whose window has reset since the reading is empty again, so it is left out.
func (s *Service) SeatUsage(seatID string) (map[string]float64, bool) {
	s.mu.Lock()
	s.loadGood()
	buckets, ok := s.good[seatID]
	s.mu.Unlock()
	if !ok {
		return nil, false
	}
	out := map[string]float64{}
	for _, b := range buckets {
		if b.ResetsAt == nil || *b.ResetsAt > now() {
			out[b.ID] = b.Utilization
		}
	}
	return out, true
}

// Install makes this snapshot the one waterfall failover reads.
func (s *Service) Install() { agents.SetSeatUsage(s.SeatUsage) }

// CronRun is builtin:usage-refresh (never forced).
func (s *Service) CronRun(ctx context.Context, logf func(string)) error {
	u := s.Refresh(ctx, false)
	codex := "no"
	if u.Codex != nil {
		codex = "yes"
	}
	logf("seats=" + itoa(len(u.Seats)) + " bifrost=" + itoa(len(u.Bifrost)) + " minimax=" + itoa(len(u.Minimax)) +
		" agy=" + itoa(len(u.Antigravity)) + " cursor=" + itoa(len(u.Cursor)) + " codex=" + codex)
	return nil
}

// Register mounts GET /api/v2/status/usage?refresh=1|force. A read serves the snapshot; refresh=1,
// refresh=force (also drops the seat cache) or no snapshot yet rebuild it first.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("GET /api/v2/status/usage", api.Handle(func(r *http.Request) (any, error) {
		refresh := r.URL.Query().Get("refresh")
		if refresh == "1" || refresh == "force" || s.Current() == nil {
			s.Refresh(r.Context(), refresh == "force")
		}
		if snap := s.Current(); snap != nil {
			return snap, nil
		}
		return empty(), nil
	}))
}
