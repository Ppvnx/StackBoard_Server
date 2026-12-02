//go:build conformance

package apiv2

// The v2 alerts group — Monitoring › Alerts, with the bundled Grafana source read from a FAKE Grafana
// on a local port that sits behind a fake sign-in gate (a cookie, else a 302 to a login page — what
// a Google SSO proxy or Cloudflare Access does), so the Alertmanager request (path, filters, token,
// the gate's cookie) and the mapping to the wire shape are both proven over the wire. An installed
// extension's `host.alerts` source is proven in extensions_test.go on its fixture. The Sign in
// itself needs a human in a Chrome window; what is asserted of it is that a bad URL is refused
// before any window opens.
//
// Grafana is `default_enabled: false` with a setup step, so each test that needs it stamps the
// step, switches it on and restores it off: that switch, and the action items and notifications
// `builtin:alerts-watch` files, are host-wide.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

const alertsGate = "gate_sso=signed"

// alertsGrafana is the fake Grafana: it records the last request it saw and answers `served`.
type alertsGrafana struct {
	mu                sync.Mutex
	url, auth, cookie string
	served            []any
}

func (g *alertsGrafana) seen() (url, auth, cookie string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.url, g.auth, g.cookie
}

func (g *alertsGrafana) serve(alerts []any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.served = alerts
}

// alertsRunJob runs a cron job on demand and waits for that run to finish.
func alertsRunJob(t *testing.T, id V) {
	t.Helper()
	// By run id, not a count: the history is capped at `cron.keep_runs`.
	runs := func() V { return Get(t, "/api/v2/cron-jobs").Get("items").ByID(id).Get("runs") }
	var last int64
	for _, r := range runs().Arr() {
		last = max(last, r.Get("id").Int())
	}
	API(t, "POST", fmt.Sprintf("/api/v2/cron-jobs/%v/run", id.Raw()), nil)
	var run V
	Until(t, fmt.Sprintf("cron job %v to finish", id.Raw()), 20*time.Second, func() bool {
		run = runs().Find(func(r V) bool { return r.Get("id").Int() > last && r.Get("status").Str() != "running" })
		return !run.Null()
	})
	Eq(t, run.Get("status"), "success", run.Get("log").Str())
}

func TestAlerts(t *testing.T) {
	// Unique per run: an alert's action item is filed once per firing episode (source, id,
	// startsAt) — forever.
	startedAt := time.Now().Truncate(time.Second)
	started := startedAt.UTC().Format("2006-01-02T15:04:05.000Z")
	startedMs := startedAt.UnixMilli()
	fingerprint := fmt.Sprintf("f%d", time.Now().UnixMilli())
	brief := "[critical] HighCPU — CPU over 90% for 5m\n" +
		"Source: Grafana · firing since " + started + "\n" +
		"Labels: instance=api-1\n" +
		"runbook_url: https://runbooks.invalid/cpu\n" +
		"Link: https://grafana.invalid/alerting/grafana/u1/view"
	firing := []any{
		J{
			"fingerprint":  fingerprint,
			"labels":       J{"alertname": "HighCPU", "severity": "critical", "instance": "api-1", "__alert_rule_uid__": "u1"},
			"annotations":  J{"summary": "CPU over 90% for 5m", "runbook_url": "https://runbooks.invalid/cpu", "__orgId__": "1"},
			"startsAt":     started,
			"generatorURL": "https://grafana.invalid/alerting/grafana/u1/view",
			"status":       J{"state": "active", "silencedBy": A{}, "inhibitedBy": A{}},
		},
		J{"labels": J{"alertname": "no fingerprint"}},
		J{"fingerprint": "hb", "labels": J{"alertname": "Watchdog", "heartbeat": "true"}, "startsAt": started},
	}

	grafana := &alertsGrafana{served: firing}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grafana.mu.Lock()
		grafana.url, grafana.auth, grafana.cookie = r.URL.RequestURI(), r.Header.Get("authorization"), r.Header.Get("cookie")
		served := grafana.served
		grafana.mu.Unlock()
		if r.Header.Get("cookie") != alertsGate {
			w.Header().Set("location", "https://sso.invalid/start")
			w.WriteHeader(302)
			return
		}
		if r.Header.Get("authorization") != "Bearer glsa_good" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"message":"invalid API key"}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(served)
	}))
	t.Cleanup(srv.Close)
	grafanaURL := srv.URL + "/"

	patch := func(t *testing.T, body J) { API(t, "PATCH", "/api/v2/extensions/grafana", body) }
	// withGrafana runs fn with Grafana on and signed in as token + cookie, then switches it back off.
	withGrafana := func(t *testing.T, token, cookie string, fn func()) {
		t.Helper()
		API(t, "POST", "/api/v2/extensions/grafana/setup", nil)
		patch(t, J{"enabled": true, "config": J{"url": grafanaURL, "token": token, "cookie": cookie, "ignore": "heartbeat=true"}})
		defer patch(t, J{"enabled": false, "config": J{"url": nil, "token": nil, "cookie": nil, "ignore": nil}})
		fn()
	}
	sourceOf := func(sources V) V { return sources.ByID("grafana") }

	t.Run("GET /api/v2/alerts", func(t *testing.T) {
		t.Run("lists no Grafana source while the extension is off", func(t *testing.T) {
			True(t, sourceOf(Get(t, "/api/v2/alerts").Get("sources")).Null())
		})

		t.Run("reads Grafana's firing alerts with the token and the gate's cookie, and maps them", func(t *testing.T) {
			withGrafana(t, "glsa_good", alertsGate, func() {
				r := Get(t, "/api/v2/alerts")
				Eq(t, sourceOf(r.Get("sources")), J{"id": "grafana", "name": "Grafana", "error": nil})
				url, auth, cookie := grafana.seen()
				Eq(t, url, "/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false",
					"active only, silenced and inhibited left out; the trailing slash on the URL is trimmed")
				Eq(t, auth, "Bearer glsa_good")
				Eq(t, cookie, alertsGate, "the sign-in window's session gets it past the gate")
				Eq(t, r.Get("items").Filter(func(a V) bool { return a.Get("source").Str() == "grafana" }), A{J{
					"source":      "grafana",
					"id":          fingerprint,
					"title":       "HighCPU",
					"severity":    "critical",
					"summary":     "CPU over 90% for 5m",
					"labels":      J{"alertname": "HighCPU", "severity": "critical", "instance": "api-1"},
					"annotations": J{"summary": "CPU over 90% for 5m", "runbook_url": "https://runbooks.invalid/cpu"},
					"started_at":  startedMs,
					"url":         "https://grafana.invalid/alerting/grafana/u1/view",
					"brief":       brief,
				}}, "Grafana's own __ keys dropped; no fingerprint, or an ignored label (the heartbeat), skipped")
			})
		})

		t.Run("a lapsed gate session reads as 'sign in again' — one notification whose button signs in, cleared by the next good read", func(t *testing.T) {
			lapsed := func() int {
				return len(Get(t, "/api/v2/notifications").Get("items").Filter(func(n V) bool {
					return n.Get("read_at").Null() && strings.HasPrefix(n.Get("title").Str(), "Grafana's sign-in has lapsed")
				}))
			}
			withGrafana(t, "glsa_good", "gate_sso=expired", func() {
				r := Get(t, "/api/v2/alerts")
				Match(t, sourceOf(r.Get("sources")).Get("error").Str(), `sign-in page — press Sign in on the Grafana card again`)
				True(t, !r.Get("items").Some(func(a V) bool { return a.Get("source").Str() == "grafana" }))
				Get(t, "/api/v2/alerts")
				Eq(t, lapsed(), 1, "one row, however many reads fail")
				item := Get(t, "/api/v2/action-items").Get("items").Find(func(i V) bool {
					return i.Get("status").Str() == "pending" && i.Get("title").Str() == "Sign in to Grafana again"
				})
				Eq(t, item.Get("source_link"), "/api/v2/grafana/connect", "its button runs Sign in")
			})
			withGrafana(t, "glsa_good", alertsGate, func() {
				Get(t, "/api/v2/alerts")
				Eq(t, lapsed(), 0, "a good read clears it")
			})
		})

		t.Run("a rejected token is the source's error, not a failed response", func(t *testing.T) {
			withGrafana(t, "glsa_bad", alertsGate, func() {
				Match(t, sourceOf(Get(t, "/api/v2/alerts").Get("sources")).Get("error").Str(), `answered 401 — press Sign in`)
			})
		})

		t.Run("History: an episode ends on the first GOOD read it is gone from, never on a failed one, and re-opens if listed again", func(t *testing.T) {
			mine := func(history V) []V {
				return history.Filter(func(e V) bool {
					return e.Get("alert", "source").Str() == "grafana" && e.Get("alert", "id").Str() == fingerprint
				})
			}
			withGrafana(t, "glsa_good", alertsGate, func() {
				Eq(t, len(mine(Get(t, "/api/v2/alerts").Get("history"))), 0, "firing is not history")
			})
			withGrafana(t, "glsa_bad", alertsGate, func() {
				Eq(t, len(mine(Get(t, "/api/v2/alerts").Get("history"))), 0, "a failed read ends nothing")
			})
			grafana.serve([]any{})
			func() {
				defer grafana.serve(firing)
				withGrafana(t, "glsa_good", alertsGate, func() {
					before := time.Now().UnixMilli()
					r := Get(t, "/api/v2/alerts")
					True(t, !r.Get("items").Some(func(a V) bool { return a.Get("id").Str() == fingerprint }))
					ended := mine(r.Get("history"))
					True(t, len(ended) > 0 && ended[0].Get("ended_at").Int() >= before, "ended by this read")
					Eq(t, ended[0].Get("alert", "brief"), brief, "the alert as last seen firing")
					Eq(t, ended[0].Get("alert", "started_at"), startedMs)
				})
			}()
			withGrafana(t, "glsa_good", alertsGate, func() {
				Eq(t, len(mine(Get(t, "/api/v2/alerts").Get("history"))), 0, "listed again = firing again")
			})
		})

		t.Run("alerts-watch files ONE Start-task item and ONE notification per firing episode", func(t *testing.T) {
			withGrafana(t, "glsa_good", alertsGate, func() {
				job := Get(t, "/api/v2/cron-jobs").Get("items").Find(func(j V) bool { return j.Get("key").Str() == "builtin:alerts-watch" })
				True(t, !job.Null(), "the job is seeded")
				ref := fmt.Sprintf("grafana:alert:%s:%d", fingerprint, startedMs)
				// Twice: a still-firing alert is not news on the second pass.
				alertsRunJob(t, job.Get("id"))
				alertsRunJob(t, job.Get("id"))
				items := Get(t, "/api/v2/action-items").Get("items").Filter(func(i V) bool { return i.Get("source_ref").Str() == ref })
				Eq(t, len(items), 1, "one item for the episode")
				item := items[0]
				Eq(t, item.Get("kind"), "task", "Accept = Start task, with the brief")
				Eq(t, item.Get("source"), "extension", "gated by the grafana switch")
				Eq(t, item.Get("title"), "Investigate: HighCPU")
				Eq(t, item.Get("detail"), "Please investigate the following alert:\n\n"+brief)
				Eq(t, item.Get("source_link"), "https://grafana.invalid/alerting/grafana/u1/view")
				title := "Alert firing: HighCPU — CPU over 90% for 5m"
				notes := Get(t, "/api/v2/notifications").Get("items").Filter(func(n V) bool { return n.Get("title").Str() == title })
				Eq(t, len(notes), 1, "one notification for the episode")
				API(t, "POST", fmt.Sprintf("/api/v2/action-items/%d/dismiss", item.Get("id").Int()), nil)
			})
		})

		t.Run("the probe says how many are firing", func(t *testing.T) {
			withGrafana(t, "glsa_good", alertsGate, func() {
				probe := Get(t, "/api/v2/status?refresh=grafana").Get("items").ByID("grafana")
				Eq(t, probe.Get("ok"), true)
				Match(t, probe.Get("detail").Str(), `1 firing$`)
			})
		})
	})

	t.Run("POST /api/v2/grafana/connect", func(t *testing.T) {
		t.Run("refuses a URL that is not http(s) before any window opens", func(t *testing.T) {
			withGrafana(t, "glsa_good", alertsGate, func() {
				Status(t, Do(t, "POST", "/api/v2/grafana/connect", J{"url": "file:///etc/passwd"}), 400)
			})
		})

		t.Run("is withdrawn while the extension is off", func(t *testing.T) {
			Status(t, Do(t, "POST", "/api/v2/grafana/connect", "{}"), 404)
		})
	})
}
