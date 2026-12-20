package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/git"
	"github.com/Ppvnx/StackBoard_Server/internal/paths"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// AnthropicBase is the OAuth usage/profile host (a var for tests).
var AnthropicBase = "https://api.anthropic.com"

const (
	tokenCacheMs   = 10 * 60_000
	profileCacheMs = 30 * 60_000
	lastGoodMaxMs  = 3 * 60 * 60_000
)

// KeychainLoginArgs is keychainLoginArgs (lib/claude_oauth.ts): the ACCOUNT is part of the key — by
// service alone `security` returns whichever item it finds first. The short name from the user record,
// not $USER: an SSO login hands GUI-launched apps USER=<the email alias>, which matches no item.
func KeychainLoginArgs() []string {
	u := ""
	if cu, err := user.Current(); err == nil {
		u = cu.Username
	}
	if u == "" {
		u = os.Getenv("USER")
	}
	return []string{"find-generic-password", "-a", u, "-s", "Claude Code-credentials", "-w"}
}

func accessToken(text string) string {
	var creds struct {
		ClaudeAiOauth *struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal([]byte(text), &creds) != nil || creds.ClaudeAiOauth == nil {
		return ""
	}
	return creds.ClaudeAiOauth.AccessToken
}

// ReadOrganizationUUID is readOrganizationUuid (lib/claude_oauth.ts): the local Claude Code login's
// organization, from ~/.claude.json oauthAccount.organizationUuid. "" when unreadable or absent.
func ReadOrganizationUUID() string {
	b, err := os.ReadFile(filepath.Join(paths.Home(), ".claude.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		OAuthAccount *struct {
			OrganizationUUID string `json:"organizationUuid"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(b, &cfg) != nil || cfg.OAuthAccount == nil {
		return ""
	}
	return cfg.OAuthAccount.OrganizationUUID
}

// ReadKeychainOAuthToken is readKeychainOAuthToken: the local Claude Code login's OAuth token — the
// macOS login keychain, else ~/.claude/.credentials.json. "" when there is none.
func ReadKeychainOAuthToken(ctx context.Context) string {
	if runtime.GOOS == "darwin" {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := exec.CommandContext(c, "security", KeychainLoginArgs()...).Output()
		cancel()
		if err == nil {
			if t := accessToken(string(out)); t != "" {
				return t
			}
		}
	}
	b, err := os.ReadFile(filepath.Join(paths.Home(), ".claude", ".credentials.json"))
	if err != nil {
		return ""
	}
	return accessToken(string(b))
}

// readRemoteOAuthToken reads the token a REMOTE host is logged in with, over the multiplexed ssh
// connection (the credentials file, then that host's keychain). "" = none / unreachable.
func readRemoteOAuthToken(host string) string {
	out, err := git.RunRemote(host, `cat "$HOME/.claude/.credentials.json" 2>/dev/null || `+
		`security find-generic-password -a "$USER" -s "Claude Code-credentials" -w 2>/dev/null || true`, 10*time.Second)
	if err != nil {
		return ""
	}
	return accessToken(strings.TrimSpace(out))
}

type account struct {
	email      *string
	subscribed bool
	tier       *string
	expires    int64
}

type usageResult struct {
	available bool
	buckets   []Bucket
	reason    string
}

type usageEntry struct {
	result  usageResult
	expires int64
	goodAt  int64
}

type inflight[T any] struct {
	done chan struct{}
	v    T
}

// seatCaches are the per-token caches (in-flight deduped).
type seatCaches struct {
	mu      sync.Mutex
	profile map[string]account
	usage   map[string]usageEntry
	pending map[string]*inflight[usageResult]
}

func (c *seatCaches) clear() {
	c.mu.Lock()
	c.usage = nil
	c.mu.Unlock()
}

var deadSubscription = regexp.MustCompile(`(?i)^(canceled|cancelled|expired|inactive|unpaid)$`)

func (s *Service) oauthGet(ctx context.Context, path, token string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, AnthropicBase+path, nil)
	req.Header.Set("authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	// An unidentified caller is throttled far harder than Claude Code itself.
	req.Header.Set("User-Agent", "claude-code/2.1.259")
	res, err := s.client().Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	res.Body = cancelOnClose{res.Body, cancel}
	return res, nil
}

type cancelOnClose struct {
	body interface {
		Read([]byte) (int, error)
		Close() error
	}
	cancel func()
}

func (c cancelOnClose) Read(p []byte) (int, error) { return c.body.Read(p) }
func (c cancelOnClose) Close() error               { err := c.body.Close(); c.cancel(); return err }

func now() int64 { return time.Now().UnixMilli() }

// account is fetchAccountWithToken: who the seat bills as, its plan, and whether the subscription is
// live. A failed lookup defaults to subscribed — only a profile that POSITIVELY says dead drops a seat.
func (s *Service) account(ctx context.Context, token string) account {
	c := &s.seats
	c.mu.Lock()
	if a, ok := c.profile[token]; ok && a.expires > now() {
		c.mu.Unlock()
		return a
	}
	c.mu.Unlock()
	a := account{subscribed: true}
	if res, err := s.oauthGet(ctx, "/api/oauth/profile", token); err == nil {
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			var p struct {
				Account *struct {
					Email        *string `json:"email"`
					HasClaudeMax bool    `json:"has_claude_max"`
					HasClaudePro bool    `json:"has_claude_pro"`
				} `json:"account"`
				Organization *struct {
					SeatTier           *string `json:"seat_tier"`
					SubscriptionStatus *string `json:"subscription_status"`
				} `json:"organization"`
			}
			if json.NewDecoder(res.Body).Decode(&p) == nil {
				var max, pro bool
				var seatTier, status *string
				if p.Account != nil {
					a.email, max, pro = p.Account.Email, p.Account.HasClaudeMax, p.Account.HasClaudePro
				}
				if p.Organization != nil {
					seatTier, status = p.Organization.SeatTier, p.Organization.SubscriptionStatus
				}
				switch {
				case max:
					a.tier = strp("max")
				case pro:
					a.tier = strp("pro")
				default:
					a.tier = seatTier
				}
				st := ""
				if status != nil {
					st = *status
				}
				a.subscribed = !(deadSubscription.MatchString(st) && !max && !pro && (seatTier == nil || *seatTier == ""))
			}
		}
		res.Body.Close()
	}
	a.expires = now() + profileCacheMs
	c.mu.Lock()
	if c.profile == nil {
		c.profile = map[string]account{}
	}
	c.profile[token] = a
	c.mu.Unlock()
	return a
}

func strp(s string) *string { return &s }

func isoMs(v any) *int64 {
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	ms := t.UnixMilli()
	return &ms
}

var claudeBuckets = []struct{ key, id, label string }{
	{"five_hour", "session", "Current session"},
	{"seven_day", "weekly", "Weekly · all models"},
	{"seven_day_opus", "weekly_opus", "Weekly · Opus"},
	{"seven_day_sonnet", "weekly_sonnet", "Weekly · Sonnet"},
}

var (
	wordStart = regexp.MustCompile(`\b\w`)
	spaces    = regexp.MustCompile(`\s+`)
)

// ParseClaudeUsage turns the OAuth usage body into buckets: the session always (0% when absent), the
// known weeklies unless idle, any other seven_day_<model> above the all-models weekly, and scoped
// weekly limits[] by model display name.
func ParseClaudeUsage(body []byte) ([]Bucket, error) {
	v, err := settings.Parse(body)
	if err != nil {
		return nil, err
	}
	o, _ := v.(*settings.Obj)
	if o == nil {
		o = settings.NewObj()
	}
	bucketOf := func(k string) (*settings.Obj, float64, bool) {
		b, _ := o.Get(k).(*settings.Obj)
		if b == nil {
			return nil, 0, false
		}
		u, ok := b.Get("utilization").(float64)
		return b, u, ok
	}
	buckets := []Bucket{}
	for _, b := range claudeBuckets {
		raw, util, ok := bucketOf(b.key)
		if !ok {
			if b.id == "session" {
				buckets = append(buckets, Bucket{ID: b.id, Label: b.label})
			}
			continue
		}
		reset := raw.Get("resets_at")
		if b.id != "session" && util == 0 && !truthy(reset) {
			continue
		}
		buckets = append(buckets, Bucket{ID: b.id, Label: b.label, Utilization: util, ResetsAt: isoMs(reset)})
	}
	_, weekly, _ := bucketOf("seven_day")
	known := map[string]bool{}
	for _, b := range claudeBuckets {
		known[b.key] = true
	}
	for _, k := range o.Keys() {
		if !strings.HasPrefix(k, "seven_day_") || known[k] {
			continue
		}
		raw, util, ok := bucketOf(k)
		if !ok || util <= weekly {
			continue
		}
		suffix := strings.TrimPrefix(k, "seven_day_")
		model := wordStart.ReplaceAllStringFunc(strings.ReplaceAll(suffix, "_", " "), strings.ToUpper)
		buckets = append(buckets, Bucket{ID: "weekly_" + suffix, Label: "Weekly · " + model, Utilization: util, ResetsAt: isoMs(raw.Get("resets_at"))})
	}
	limits, _ := o.Get("limits").([]any)
	for _, l := range limits {
		lo, _ := l.(*settings.Obj)
		if lo == nil || lo.Get("kind") != "weekly_scoped" {
			continue
		}
		pct, ok := lo.Get("percent").(float64)
		if !ok {
			continue
		}
		var model string
		if scope, _ := lo.Get("scope").(*settings.Obj); scope != nil {
			if m, _ := scope.Get("model").(*settings.Obj); m != nil {
				model, _ = m.Get("display_name").(string)
			}
		}
		model = strings.TrimSpace(model)
		if model == "" || (pct == 0 && !truthy(lo.Get("resets_at"))) {
			continue
		}
		id := "weekly_" + spaces.ReplaceAllString(strings.ToLower(model), "_")
		dup := false
		for _, b := range buckets {
			dup = dup || b.ID == id
		}
		if !dup {
			buckets = append(buckets, Bucket{ID: id, Label: "Weekly · " + model, Utilization: pct, ResetsAt: isoMs(lo.Get("resets_at"))})
		}
	}
	return buckets, nil
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case float64:
		return x != 0
	case *settings.Obj, []any:
		return true
	}
	return false
}

// usage is fetchUsageWithToken: per token, in-flight deduped, a success cached 10 min; a failure is
// cached for the server's retry-after (clamped 30 s–2 h) and, within 3 h of the last good result,
// re-serves the LAST GOOD buckets rather than blanking the seat.
func (s *Service) usage(ctx context.Context, token string) usageResult {
	c := &s.seats
	c.mu.Lock()
	if e, ok := c.usage[token]; ok && e.expires > now() {
		c.mu.Unlock()
		return e.result
	}
	if p, ok := c.pending[token]; ok {
		c.mu.Unlock()
		<-p.done
		return p.v
	}
	p := &inflight[usageResult]{done: make(chan struct{})}
	if c.pending == nil {
		c.pending = map[string]*inflight[usageResult]{}
	}
	c.pending[token] = p
	c.mu.Unlock()

	result, retryAfterMs := s.fetchUsage(ctx, token)
	c.mu.Lock()
	if c.usage == nil {
		c.usage = map[string]usageEntry{}
	}
	if result.available {
		c.usage[token] = usageEntry{result: result, expires: now() + tokenCacheMs, goodAt: now()}
	} else {
		ttl := int64(math.Min(math.Max(30_000, float64(retryAfterMs)), 2*60*60_000))
		prev, had := c.usage[token]
		if had && prev.goodAt != 0 && prev.result.available && now()-prev.goodAt < lastGoodMaxMs {
			c.usage[token] = usageEntry{result: prev.result, expires: now() + ttl, goodAt: prev.goodAt}
			result = prev.result
		} else {
			c.usage[token] = usageEntry{result: result, expires: now() + ttl}
		}
	}
	delete(c.pending, token)
	c.mu.Unlock()
	p.v = result
	close(p.done)
	return result
}

func (s *Service) fetchUsage(ctx context.Context, token string) (usageResult, int64) {
	res, err := s.oauthGet(ctx, "/api/oauth/usage", token)
	if err != nil {
		return usageResult{reason: err.Error()}, 0
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		ra, _ := strconv.ParseFloat(strings.TrimSpace(res.Header.Get("retry-after")), 64)
		if math.IsNaN(ra) || math.IsInf(ra, 0) {
			ra = 0
		}
		reason := fmt.Sprintf("HTTP %d", res.StatusCode)
		if res.StatusCode == 401 {
			reason = "token expired — run `claude` to refresh, then retry"
		}
		return usageResult{reason: reason}, int64(ra * 1000)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil {
		return usageResult{reason: err.Error()}, 0
	}
	buckets, err := ParseClaudeUsage(raw)
	if err != nil {
		return usageResult{reason: err.Error()}, 0
	}
	return usageResult{available: true, buckets: buckets}, 0
}

func seatOf(id, label string, tier *string, u usageResult) Seat {
	st := Seat{ID: id, Label: label, Tier: tier, Available: u.available, Buckets: []Bucket{}}
	if u.available {
		st.Buckets = u.buckets
	} else {
		r := u.reason
		st.Reason = &r
	}
	return st
}

// claudeSeats are the Claude subscription seats: the keychain login (Claude harness on), each
// provider's CLAUDE_CODE_OAUTH_TOKEN (deduped by token), then each remote ssh host's login — collapsed
// to one row per account (email, else the exact 5-hour reset instant), dead subscriptions and
// unread seats dropped.
func (s *Service) claudeSeats(ctx context.Context, st settings.Settings, v view) []Seat {
	claudeOn := st.ExtensionEnabled("claude")
	type target struct {
		id, label, token string
		provider         *string
	}
	var targets []target
	seenTokens := map[string]bool{}
	if claudeOn {
		kc := ReadKeychainOAuthToken(ctx)
		targets = append(targets, target{"default", "Default (keychain)", kc, v.keychainClaude()})
		if kc != "" {
			seenTokens[kc] = true
		}
		for _, p := range v.Providers {
			tok := p.Env["CLAUDE_CODE_OAUTH_TOKEN"]
			if tok == "" || seenTokens[tok] {
				continue
			}
			seenTokens[tok] = true
			targets = append(targets, target{"provider:" + p.ID, p.Label, tok, p.name()})
		}
	}
	type resolved struct {
		seat Seat
		acct account
	}
	res := make([]resolved, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(i int, t target) {
			defer wg.Done()
			if t.token == "" {
				res[i] = resolved{seatOf(t.id, t.label, nil, usageResult{reason: "no Claude Code credentials — run `claude /login`"}), account{subscribed: true}}
				res[i].seat.Provider = t.provider
				return
			}
			var u usageResult
			var a account
			var inner sync.WaitGroup
			inner.Add(2)
			go func() { defer inner.Done(); u = s.usage(ctx, t.token) }()
			go func() { defer inner.Done(); a = s.account(ctx, t.token) }()
			inner.Wait()
			label := t.label
			if a.email != nil && *a.email != "" {
				label = t.label + " (" + *a.email + ")"
				if t.id == "default" {
					label = *a.email
				}
			}
			res[i] = resolved{seatOf(t.id, label, a.tier, u), a}
			res[i].seat.Provider = t.provider
		}(i, t)
	}
	wg.Wait()

	seenEmails := map[string]bool{}
	for _, r := range res {
		if r.acct.email != nil && *r.acct.email != "" {
			seenEmails[*r.acct.email] = true
		}
	}
	seenAccounts := map[string]int{} // fingerprint → index in seats
	var seats []Seat
	for _, r := range res {
		if !r.acct.subscribed {
			continue // a cancelled/expired subscription bills nothing
		}
		fp := ""
		if r.acct.email != nil {
			fp = *r.acct.email // email ?? reset: an empty email is still the email
		} else if r.seat.Available {
			for _, b := range r.seat.Buckets {
				if b.ID == "session" && b.ResetsAt != nil {
					fp = "reset:" + strconv.FormatInt(*b.ResetsAt, 10)
				}
			}
		}
		if fp != "" {
			if i, dup := seenAccounts[fp]; dup {
				// One account, two tokens: keep one row, but remember the other id — the waterfall
				// looks a launcher's seat up by it, and a miss reads as "unknown, has budget".
				kept := &seats[i]
				if !kept.Available && r.seat.Available { // prefer the token whose read succeeded
					r.seat.Aliases = append(kept.Aliases, kept.ID)
					*kept = r.seat
				} else {
					kept.Aliases = append(kept.Aliases, r.seat.ID)
				}
				continue
			}
			seenAccounts[fp] = len(seats)
		}
		seats = append(seats, r.seat)
	}

	if s.RemoteHosts != nil {
		var mu sync.Mutex
		hosts := s.RemoteHosts()
		remote := make([]*Seat, len(hosts))
		var rwg sync.WaitGroup
		for i, host := range hosts {
			rwg.Add(1)
			go func(i int, host string) {
				defer rwg.Done()
				tok := readRemoteOAuthToken(host)
				if tok == "" {
					return // no OAuth login on the host (or unreachable): no seat
				}
				mu.Lock()
				dupTok := seenTokens[tok]
				mu.Unlock()
				if dupTok {
					return
				}
				a := s.account(ctx, tok)
				if !a.subscribed {
					return
				}
				mu.Lock()
				if a.email != nil && seenEmails[*a.email] {
					mu.Unlock()
					return
				}
				seenTokens[tok] = true
				if a.email != nil {
					seenEmails[*a.email] = true
				}
				mu.Unlock()
				u := s.usage(ctx, tok)
				id, label := "remote:"+host, host
				if a.email != nil && *a.email != "" {
					id, label = "remote:"+*a.email, *a.email
				}
				st := seatOf(id, label, a.tier, u)
				remote[i] = &st
			}(i, host)
		}
		rwg.Wait()
		for _, r := range remote {
			if r != nil {
				seats = append(seats, *r)
			}
		}
	}
	out := []Seat{}
	for _, st := range seats {
		if st.Available { // only seats actually read: placeholders carry no usage
			out = append(out, st)
		}
	}
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }
