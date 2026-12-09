package github

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Multi-account gh (lib/gh_accounts.ts). The local gh may be logged into several accounts but uses
// only the ACTIVE one, so a repo visible only to a secondary account is invisible to every plain gh
// call. This maps a repo OWNER (lowercased) to the logged-in account that can see it: each account
// claims its own login plus its orgs, active account first (first claim wins). Cached an hour;
// concurrent refreshes share one discovery.

type account struct {
	token  string
	active bool
	login  string
}

type accountCache struct {
	at      time.Time
	byOwner map[string]account
	logins  []string // active first
	tokens  []string // parallel to logins
}

const accountsTTL = time.Hour

var (
	acctMu       sync.Mutex
	acctCache    *accountCache
	acctInflight chan struct{}
	// acctNow is swapped by tests.
	acctNow = time.Now
)

var accountRe = regexp.MustCompile(`account (\S+)`)

func ghOut(token string, args ...string) (string, error) {
	return Run(context.Background(), Opts{Token: token, Timeout: 15 * time.Second, MaxOut: 4 << 20}, args...)
}

func discover() *accountCache {
	c := &accountCache{byOwner: map[string]account{}}
	active := ""
	if out, err := ghOut("", "api", "user", "--jq", ".login"); err == nil {
		active = strings.TrimSpace(out)
	}
	// `gh auth status` exits non-zero when any account has a problem but still prints the roster
	// (historically to stderr), so both streams are read from success or failure alike.
	out, err := Run(context.Background(), Opts{Timeout: 15 * time.Second}, "auth", "status")
	status := out + "\n" + Stderr(err)
	var ordered []string
	seen := map[string]bool{}
	add := func(l string) {
		if l != "" && !seen[l] {
			seen[l] = true
			ordered = append(ordered, l)
		}
	}
	add(active)
	for _, m := range accountRe.FindAllStringSubmatch(status, -1) {
		add(m[1])
	}
	for i, login := range ordered {
		// The token for EVERY account, active included: sessions inject it as GH_TOKEN so a REMOTE gh
		// (whose own active account is independent of this machine's) authors as the owner-matched one.
		tok, err := ghOut("", "auth", "token", "--user", login)
		tok = strings.TrimSpace(tok)
		if err != nil || tok == "" {
			continue // keyring miss — the account can't be used non-interactively
		}
		c.logins = append(c.logins, login)
		c.tokens = append(c.tokens, tok)
		owners := []string{login}
		if orgs, err := ghOut(tok, "api", "user/orgs", "--paginate", "--jq", ".[].login"); err == nil {
			owners = append(owners, strings.Split(orgs, "\n")...)
		}
		for _, o := range owners {
			if k := strings.ToLower(strings.TrimSpace(o)); k != "" {
				if _, ok := c.byOwner[k]; !ok {
					c.byOwner[k] = account{token: tok, active: i == 0, login: login}
				}
			}
		}
	}
	c.at = acctNow()
	return c
}

func fresh(c *accountCache) bool { return c != nil && acctNow().Sub(c.at) < accountsTTL }

// accounts answers the cache, discovering it (once, shared) when cold or stale.
func accounts() *accountCache {
	acctMu.Lock()
	if fresh(acctCache) {
		c := acctCache
		acctMu.Unlock()
		return c
	}
	wait := acctInflight
	if wait == nil {
		wait = make(chan struct{})
		acctInflight = wait
		acctMu.Unlock()
		c := discover()
		acctMu.Lock()
		acctCache, acctInflight = c, nil
		acctMu.Unlock()
		close(wait)
		return c
	}
	acctMu.Unlock()
	<-wait
	acctMu.Lock()
	defer acctMu.Unlock()
	return acctCache
}

// warmed is the cache as it stands, kicking a background refresh when cold or stale.
func warmed() *accountCache {
	acctMu.Lock()
	c := acctCache
	acctMu.Unlock()
	if !fresh(c) {
		go accounts()
	}
	return c
}

// Warm fills the cache in the background — run once at boot so the first session spawn already
// resolves owner tokens.
func Warm() { go accounts() }

// TokenForOwner is GH_TOKEN for LOCAL gh calls touching repos under owner — "" when the active account
// is the right (or only) one, so plain gh is used. Blocks on a cold cache. (ghTokenForOwner)
func TokenForOwner(owner string) string {
	if owner == "" {
		return ""
	}
	if a, ok := accounts().byOwner[strings.ToLower(owner)]; ok && !a.active {
		return a.token
	}
	return ""
}

// TokenForOwnerSync is the owner-matched token REGARDLESS of active-ness, for the synchronous
// session-spawn path: a session env wants an explicit token so a remote gh matches too. Warmed cache
// only — cold answers "" and kicks a refresh (the next spawn gets the token).
func TokenForOwnerSync(owner string) string {
	c := warmed()
	if c == nil {
		return ""
	}
	return c.byOwner[strings.ToLower(owner)].token
}

// TokenForRemote is TokenForOwnerSync for a repo remote URL — the shape pty.StartDeps.GHToken takes.
func TokenForRemote(remoteURL string) string {
	if o := OwnerFromURL(remoteURL); o != "" {
		return TokenForOwnerSync(o)
	}
	return ""
}

// LoginForOwner is the login a write to a repo under owner goes out as — the owner-matched account,
// else the active one; "" with no gh at all. What an approved PR comment's badge names.
func LoginForOwner(owner string) string {
	c := accounts()
	if owner != "" {
		if a, ok := c.byOwner[strings.ToLower(owner)]; ok && a.login != "" {
			return a.login
		}
	}
	if len(c.logins) > 0 {
		return c.logins[0]
	}
	return ""
}

// Logins is every logged-in login, active first. With several accounts every one of them is "you".
func Logins() []string { return append([]string{}, accounts().logins...) }

// LoginsSync is Logins from the warmed cache only: cold answers nil and kicks a refresh, which every
// caller must read as "cannot tell", never as "not you".
func LoginsSync() []string {
	if c := warmed(); c != nil {
		return append([]string{}, c.logins...)
	}
	return nil
}

// setAccountsForTest installs a cache (nil clears it), after any discovery in flight lands.
func setAccountsForTest(c *accountCache) {
	acctMu.Lock()
	w := acctInflight
	acctMu.Unlock()
	if w != nil {
		<-w
	}
	acctMu.Lock()
	acctCache = c
	acctMu.Unlock()
}
