// Package googleai is the Google AI Studio connection (lib/google_ai_studio.ts, the bundled
// `google-ai-studio` extension): one Connect does, with the user's own gcloud login, everything a
// Gemini API key and an honest usage gauge need on the Google side.
//
// gcloud is used for ONE thing — minting an access token (and listing logins for the picker); every
// other step is a REST call carrying JSON, so no user-chosen value ever passes through a shell (and
// the few that reach the gcloud command line are regex-checked first). Every step is IDEMPOTENT: a
// second Connect finds the project link, the key, the topic, the subscription and both budgets it
// made before — budgets by what they FILTER on, never by name — and reuses them.
package googleai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/platform"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

const (
	openAICompatBase = "https://generativelanguage.googleapis.com/v1beta/openai"
	budgetPublisher  = "serviceAccount:billing-budget-alert@system.gserviceaccount.com"
	name             = "stackboard-ai-studio"
	keyName          = "StackBoard (Google AI Studio)"
)

var (
	accountRe = regexp.MustCompile(`^[\w.+-]+@[\w-]+(\.[\w-]+)+$`)
	billingRe = regexp.MustCompile(`^[0-9A-F]{6}-[0-9A-F]{6}-[0-9A-F]{6}$`)
	projectRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	// notEnabledYet is a freshly enabled API's answer while the enable propagates — waited out.
	notEnabledYet = regexp.MustCompile(`(?i)has not been used|is disabled`)
)

// Service holds the seams: the settings store, the gcloud runner and the HTTP client (tests swap the
// last two), and the retry pace.
type Service struct {
	Store *settings.Store
	// Gcloud runs `gcloud <command>` through the login shell; nil = the real one.
	Gcloud func(ctx context.Context, command string) (string, error)
	HTTP   *http.Client
	// Pause is how long a not-yet-enabled API or a running operation is waited on between polls.
	Pause func(d time.Duration)
	// RefreshUsage rebuilds the usage snapshot after a sign-in, so the gauge shows the credits now.
	RefreshUsage func()

	mu          sync.Mutex // one headless credit read at a time
	lastCredits string
}

func (s *Service) gcloud(ctx context.Context, command string) (string, error) {
	if s.Gcloud != nil {
		return s.Gcloud(ctx, command)
	}
	sh, args := platform.LoginShellRun(runtime.GOOS, "gcloud "+command, platform.EnvMap())
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	c := exec.CommandContext(ctx, sh, args...)
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("Command failed: gcloud %s\n%s", command, errb.String())
	}
	return out.String(), nil
}

func (s *Service) pause(d time.Duration) {
	if s.Pause != nil {
		s.Pause(d)
		return
	}
	time.Sleep(d)
}

func (s *Service) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func (s *Service) assertOn() error {
	if !s.Store.Get().ExtensionEnabled("google-ai-studio") {
		return api.Conflict("Google AI Studio is switched off — turn it on on the Extensions page")
	}
	return nil
}

var firstJSON = regexp.MustCompile(`(?m)^[\[{]`)

// jsonOut skips a login shell's banner to the command's own JSON.
func jsonOut(stdout string, v any) error {
	at := firstJSON.FindStringIndex(stdout)
	if at == nil {
		return errors.New("gcloud printed no JSON")
	}
	return json.Unmarshal([]byte(stdout[at[0]:]), v)
}

// Token is gcloudToken: an access token for a regex-checked account.
func (s *Service) Token(ctx context.Context, account string) (string, error) {
	if !accountRe.MatchString(account) {
		return "", api.Invalid("not a Google account: "+account, nil)
	}
	out, err := s.gcloud(ctx, "auth print-access-token --account="+account)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	tok := strings.TrimSpace(lines[len(lines)-1])
	if tok == "" {
		return "", errors.New("gcloud printed no token for " + account)
	}
	return tok, nil
}

// googleError is a Google API refusal: its message and HTTP status.
type googleError struct {
	msg    string
	status int
}

func (e *googleError) Error() string { return e.msg }

type obj = map[string]any

// call is one Google API call as the user; quota names the project it is accounted to.
func (s *Service) call(ctx context.Context, token, method, url string, body any, quota string) (obj, error) {
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		req, _ := http.NewRequestWithContext(cctx, method, url, rd)
		req.Header.Set("authorization", "Bearer "+token)
		req.Header.Set("content-type", "application/json")
		if quota != "" {
			req.Header.Set("x-goog-user-project", quota)
		}
		res, err := s.client().Do(req)
		if err != nil {
			cancel()
			return nil, err
		}
		text, _ := io.ReadAll(res.Body)
		res.Body.Close()
		cancel()
		data := obj{}
		_ = json.Unmarshal(text, &data)
		if res.StatusCode >= 200 && res.StatusCode <= 299 {
			return data, nil
		}
		msg := fmt.Sprintf("HTTP %d", res.StatusCode)
		if e, ok := data["error"].(obj); ok {
			if m, ok := e["message"].(string); ok {
				msg = m
			}
		}
		if res.StatusCode == 403 && notEnabledYet.MatchString(msg) && attempt < 18 {
			s.pause(5 * time.Second)
			continue
		}
		return nil, &googleError{msg, res.StatusCode}
	}
}

// done waits out a long-running operation and hands back its response.
func (s *Service) done(ctx context.Context, token, base string, op obj, quota string) (obj, error) {
	for i := 0; op["done"] != true; i++ {
		if i >= 60 {
			return nil, &googleError{fmt.Sprintf("%v still running after 2 minutes", op["name"]), 504}
		}
		s.pause(2 * time.Second)
		var err error
		if op, err = s.call(ctx, token, "GET", fmt.Sprintf("%s/%v", base, op["name"]), nil, quota); err != nil {
			return nil, err
		}
	}
	if e, ok := op["error"].(obj); ok {
		msg, _ := e["message"].(string)
		if msg == "" {
			msg = "operation failed"
		}
		return nil, &googleError{msg, 500}
	}
	r, _ := op["response"].(obj)
	if r == nil {
		r = obj{}
	}
	return r, nil
}

// all is every page of a list call.
func (s *Service) all(ctx context.Context, token, url, field, quota string) ([]obj, error) {
	var out []obj
	page := ""
	for {
		u := url
		if page != "" {
			sep := "?"
			if strings.Contains(url, "?") {
				sep = "&"
			}
			u += sep + "pageToken=" + page
		}
		p, err := s.call(ctx, token, "GET", u, nil, quota)
		if err != nil {
			return nil, err
		}
		for _, x := range asList(p[field]) {
			out = append(out, x)
		}
		page, _ = p["nextPageToken"].(string)
		if page == "" {
			return out, nil
		}
	}
}

func asList(v any) []obj {
	var out []obj
	if arr, ok := v.([]any); ok {
		for _, x := range arr {
			if o, ok := x.(obj); ok {
				out = append(out, o)
			}
		}
	}
	return out
}

func str(v any) string { s, _ := v.(string); return s }

// ── the picker ───────────────────────────────────────────────────────────

// Connection is settings.gemini.
type Connection struct {
	GcloudAccount  string `json:"gcloud_account"`
	Project        string `json:"project"`
	BillingAccount string `json:"billing_account"`
	SpendReport    string `json:"spend_report"`
}

func (s *Service) connection() Connection {
	st := s.Store.Get()
	return Connection{str(st.Lookup("gemini", "gcloud_account")), str(st.Lookup("gemini", "project")),
		str(st.Lookup("gemini", "billing_account")), str(st.Lookup("gemini", "spend_report"))}
}

// BillingAccount is one billing account the picker offers.
type BillingAccount struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Open     bool    `json:"open"`
	Currency *string `json:"currency"`
}

// Project is one ACTIVE project the picker offers.
type Project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Options is aiStudioOptionsSchema.
type Options struct {
	Available       bool             `json:"available"`
	Reason          *string          `json:"reason"`
	Accounts        []string         `json:"accounts"`
	Account         *string          `json:"account"`
	BillingAccounts []BillingAccount `json:"billing_accounts"`
	Projects        []Project        `json:"projects"`
	Connection      Connection       `json:"connection"`
}

// Options is aiStudioOptions: the gcloud logins on this machine and, for the chosen one (asked ??
// remembered ?? gcloud's ACTIVE ?? first), its billing accounts and ACTIVE projects. A login asked for
// by name must be one of this machine's — never silently swapped for another account's billing.
func (s *Service) Options(ctx context.Context, account *string) (Options, error) {
	if err := s.assertOn(); err != nil {
		return Options{}, err
	}
	empty := Options{Accounts: []string{}, BillingAccounts: []BillingAccount{}, Projects: []Project{}, Connection: s.connection()}
	out, err := s.gcloud(ctx, "auth list --format=json")
	var logins []struct {
		Account string `json:"account"`
		Status  string `json:"status"`
	}
	if err == nil {
		err = jsonOut(out, &logins)
	}
	if err != nil {
		why := "gcloud is not installed or not runnable here: " + strings.SplitN(err.Error(), "\n", 2)[0]
		empty.Reason = &why
		return empty, nil
	}
	accounts := make([]string, len(logins))
	for i, l := range logins {
		accounts[i] = l.Account
	}
	if len(accounts) == 0 {
		why := "gcloud has no logins — run `gcloud auth login`"
		empty.Reason = &why
		return empty, nil
	}
	if account != nil && !slices.Contains(accounts, *account) {
		return Options{}, api.Invalid(*account+" is not a gcloud login on this machine", nil)
	}
	pick := accounts[0]
	switch remembered := empty.Connection.GcloudAccount; {
	case account != nil:
		pick = *account
	case slices.Contains(accounts, remembered):
		pick = remembered
	default:
		for _, l := range logins {
			if l.Status == "ACTIVE" {
				pick = l.Account
				break
			}
		}
	}
	token, err := s.Token(ctx, pick)
	if err != nil {
		return Options{}, err
	}
	var billing, projects []obj
	var berr, perr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		billing, berr = s.all(ctx, token, "https://cloudbilling.googleapis.com/v1/billingAccounts", "billingAccounts", "")
	}()
	go func() {
		defer wg.Done()
		projects, perr = s.all(ctx, token, "https://cloudresourcemanager.googleapis.com/v1/projects?filter=lifecycleState:ACTIVE", "projects", "")
	}()
	wg.Wait()
	if err := errors.Join(berr, perr); err != nil {
		return Options{}, err
	}
	o := Options{Available: true, Accounts: accounts, Account: &pick, BillingAccounts: []BillingAccount{}, Projects: []Project{},
		Connection: empty.Connection}
	for _, b := range billing {
		ba := BillingAccount{ID: strings.TrimPrefix(fmt.Sprint(b["name"]), "billingAccounts/"), Name: str(b["displayName"]), Open: b["open"] == true}
		if c, ok := b["currencyCode"].(string); ok {
			ba.Currency = &c
		}
		o.BillingAccounts = append(o.BillingAccounts, ba)
	}
	for _, p := range projects {
		pr := Project{ID: fmt.Sprint(p["projectId"]), Name: fmt.Sprint(p["projectId"])}
		if n, ok := p["name"]; ok && n != nil {
			pr.Name = fmt.Sprint(n)
		}
		o.Projects = append(o.Projects, pr)
	}
	sort.SliceStable(o.Projects, func(i, j int) bool { return strings.ToLower(o.Projects[i].Name) < strings.ToLower(o.Projects[j].Name) })
	return o, nil
}

// ── Connect ──────────────────────────────────────────────────────────────

// ConnectInput is aiStudioConnectBody.
type ConnectInput struct {
	Account        string  `json:"account"`
	BillingAccount string  `json:"billing_account"`
	Project        *string `json:"project"`
	MonthlyBudget  float64 `json:"monthly_budget"`
	SpendCap       bool    `json:"spend_cap"`
}

// ConnectResult is aiStudioConnectResult.
type ConnectResult struct {
	Project        string   `json:"project"`
	BillingAccount string   `json:"billing_account"`
	Currency       string   `json:"currency"`
	ProviderID     string   `json:"provider_id"`
	Models         int      `json:"models"`
	SpendReport    string   `json:"spend_report"`
	Steps          []string `json:"steps"`
}

func amountOf(v float64, currency string) obj {
	units := math.Trunc(v)
	return obj{"specifiedAmount": obj{"currencyCode": currency, "units": fmt.Sprintf("%.0f", units), "nanos": math.Round((v - units) * 1e9)}}
}

func sameList(a any, b []string) bool {
	arr, ok := a.([]any)
	if !ok || len(arr) != len(b) {
		return false
	}
	for _, x := range b {
		if !slices.Contains(arr, any(x)) {
			return false
		}
	}
	return true
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Connect is aiStudioConnect: project → billing → APIs → a key restricted to the Gemini API → the
// spend report's Pub/Sub topic + subscription + IAM → the report budget → an optional spend cap →
// the model list → the provider and settings.gemini. Values are regex-checked BEFORE any step; a
// failing step is a 400 (Google 4xx) or 500 naming the step, with the steps already done.
func (s *Service) Connect(ctx context.Context, in ConnectInput) (*ConnectResult, error) {
	if err := s.assertOn(); err != nil {
		return nil, err
	}
	if !accountRe.MatchString(in.Account) {
		return nil, api.Invalid("not a Google account: "+in.Account, nil)
	}
	if !billingRe.MatchString(in.BillingAccount) {
		return nil, api.Invalid("not a billing account id: "+in.BillingAccount, nil)
	}
	if in.Project != nil && !projectRe.MatchString(*in.Project) {
		return nil, api.Invalid("not a project id: "+*in.Project, nil)
	}
	if !(in.MonthlyBudget > 0) {
		return nil, api.Invalid("monthly_budget must be more than 0", nil)
	}
	steps := []string{}
	step := func(what string, fn func() error) error {
		if err := fn(); err != nil {
			code := api.CodeInternal
			var g *googleError
			if errors.As(err, &g) && g.status < 500 {
				code = api.CodeInvalid
			}
			return &api.Error{Code: code, Message: what + ": " + err.Error(), Details: map[string]any{"done": append([]string{}, steps...)}}
		}
		return nil
	}
	token, err := s.Token(ctx, in.Account)
	if err != nil {
		return nil, err
	}
	const rm = "https://cloudresourcemanager.googleapis.com"
	billing := in.BillingAccount

	// 1. The project — picked, or a new empty one.
	p := ""
	if in.Project != nil {
		p = *in.Project
	} else {
		id := name + "-" + randomHex(3)
		if err := step("Create project", func() error {
			op, err := s.call(ctx, token, "POST", rm+"/v3/projects", obj{"projectId": id, "displayName": "StackBoard AI Studio"}, "")
			if err == nil {
				_, err = s.done(ctx, token, rm+"/v3", op, "")
			}
			return err
		}); err != nil {
			return nil, err
		}
		p = id
		steps = append(steps, "Created project "+id)
	}
	var number string
	if err := step("Read project", func() error {
		r, err := s.call(ctx, token, "GET", rm+"/v1/projects/"+p, nil, "")
		number = jsString(r["projectNumber"])
		return err
	}); err != nil {
		return nil, err
	}

	// 2. Billing.
	if err := step("Link billing", func() error {
		info, err := s.call(ctx, token, "GET", "https://cloudbilling.googleapis.com/v1/projects/"+p+"/billingInfo", nil, "")
		if err != nil || info["billingAccountName"] == "billingAccounts/"+billing {
			return err
		}
		if _, err := s.call(ctx, token, "PUT", "https://cloudbilling.googleapis.com/v1/projects/"+p+"/billingInfo",
			obj{"billingAccountName": "billingAccounts/" + billing}, ""); err != nil {
			return err
		}
		steps = append(steps, fmt.Sprintf("Linked %s to billing account %s", p, billing))
		return nil
	}); err != nil {
		return nil, err
	}

	// 3. The APIs — not under the project as quota: it cannot be its own quota project for the very
	// call that enables what that needs.
	if err := step("Enable APIs", func() error {
		ids := []string{}
		for _, s := range []string{"generativelanguage", "apikeys", "pubsub", "billingbudgets", "cloudbilling"} {
			ids = append(ids, s+".googleapis.com")
		}
		op, err := s.call(ctx, token, "POST", "https://serviceusage.googleapis.com/v1/projects/"+number+"/services:batchEnable", obj{"serviceIds": ids}, "")
		if err == nil {
			_, err = s.done(ctx, token, "https://serviceusage.googleapis.com/v1", op, "")
		}
		return err
	}); err != nil {
		return nil, err
	}

	// 4. The key, restricted to the Gemini API.
	const keys = "https://apikeys.googleapis.com/v2"
	var keyString string
	if err := step("API key", func() error {
		existing, err := s.all(ctx, token, keys+"/projects/"+number+"/locations/global/keys", "keys", p)
		if err != nil {
			return err
		}
		var key obj
		for _, k := range existing {
			if k["displayName"] == keyName {
				key = k
				break
			}
		}
		if key == nil {
			op, err := s.call(ctx, token, "POST", keys+"/projects/"+number+"/locations/global/keys",
				obj{"displayName": keyName, "restrictions": obj{"apiTargets": []obj{{"service": "generativelanguage.googleapis.com"}}}}, p)
			if err != nil {
				return err
			}
			if key, err = s.done(ctx, token, keys, op, p); err != nil {
				return err
			}
			steps = append(steps, "Created an API key restricted to the Gemini API")
		}
		r, err := s.call(ctx, token, "GET", fmt.Sprintf("%s/%v/keyString", keys, key["name"]), nil, p)
		keyString = jsString(r["keyString"])
		return err
	}); err != nil {
		return nil, err
	}

	// 5. Where Google publishes its spend report.
	const ps = "https://pubsub.googleapis.com/v1"
	topic := "projects/" + p + "/topics/" + name
	subscription := "projects/" + p + "/subscriptions/" + name
	if err := step("Spend report topic", func() error {
		create := func(url string, body obj, what string) error {
			if _, err := s.call(ctx, token, "PUT", url, body, p); err != nil {
				var g *googleError
				if errors.As(err, &g) && g.status == 409 {
					return nil // already there
				}
				return err
			}
			steps = append(steps, "Created "+what)
			return nil
		}
		if err := create(ps+"/"+topic, obj{}, "the spend report topic "+topic); err != nil {
			return err
		}
		if err := create(ps+"/"+subscription, obj{"topic": topic, "ackDeadlineSeconds": 30, "messageRetentionDuration": "604800s"},
			"the subscription "+subscription); err != nil {
			return err
		}
		policy, err := s.call(ctx, token, "GET", ps+"/"+topic+":getIamPolicy", nil, p)
		if err != nil {
			return err
		}
		bindings, _ := policy["bindings"].([]any)
		var publisher obj
		for _, b := range bindings {
			if o, ok := b.(obj); ok && o["role"] == "roles/pubsub.publisher" {
				publisher = o
				break
			}
		}
		if publisher != nil {
			members, _ := publisher["members"].([]any)
			if slices.Contains(members, any(budgetPublisher)) {
				return nil
			}
			publisher["members"] = append(members, budgetPublisher)
		} else {
			bindings = append(bindings, obj{"role": "roles/pubsub.publisher", "members": []any{budgetPublisher}})
		}
		policy["bindings"] = bindings
		if _, err := s.call(ctx, token, "POST", ps+"/"+topic+":setIamPolicy", obj{"policy": policy}, p); err != nil {
			return err
		}
		steps = append(steps, "Let Cloud Billing publish to the topic")
		return nil
	}); err != nil {
		return nil, err
	}

	// 6. Budgets, in the billing account's currency.
	bb := "https://billingbudgets.googleapis.com/v1/billingAccounts/" + billing + "/budgets"
	var currency string
	if err := step("Read billing account", func() error {
		r, err := s.call(ctx, token, "GET", "https://cloudbilling.googleapis.com/v1/billingAccounts/"+billing, nil, p)
		currency = jsString(r["currencyCode"])
		return err
	}); err != nil {
		return nil, err
	}
	amount := amountOf(in.MonthlyBudget, currency)
	scope := []string{"projects/" + number}
	var budgets []obj
	if err := step("Read budgets", func() (err error) {
		budgets, err = s.all(ctx, token, bb, "budgets", p)
		return err
	}); err != nil {
		return nil, err
	}
	filter := func(b obj) obj { f, _ := b["budgetFilter"].(obj); return f }
	if err := step("Spend report budget", func() error {
		// Scoped to the PROJECT: Google refuses a second budget over the same project + service as a
		// spend cap, and in a project holding only the Gemini API the two measure the same spend.
		body := obj{
			"displayName":       "StackBoard spend report · " + p,
			"budgetFilter":      obj{"projects": scope, "creditTypesTreatment": "EXCLUDE_ALL_CREDITS", "calendarPeriod": "MONTH"},
			"amount":            amount,
			"thresholdRules":    []obj{{"thresholdPercent": 1}},
			"notificationsRule": obj{"pubsubTopic": topic, "schemaVersion": "1.0"},
		}
		var mine obj
		for _, b := range budgets {
			f := filter(b)
			if sameList(f["projects"], scope) && len(asAny(f["services"])) == 0 && !truthy(b["spendCap"]) {
				mine = b
				break
			}
		}
		if mine == nil {
			if _, err := s.call(ctx, token, "POST", bb, body, p); err != nil {
				return err
			}
			steps = append(steps, fmt.Sprintf("Created the spend report budget (%s %v/month)", currency, jsNum(in.MonthlyBudget)))
			return nil
		}
		// Report only what actually changes.
		rule, _ := mine["notificationsRule"].(obj)
		sameTopic := rule["pubsubTopic"] == topic
		was, _ := mine["amount"].(obj)
		spec, _ := was["specifiedAmount"].(obj)
		units := api.JSNumber(jsString(spec["units"]))
		nanos, _ := spec["nanos"].(float64)
		sameAmount := spec != nil && spec["currencyCode"] == currency && units+nanos/1e9 == in.MonthlyBudget
		if sameTopic && sameAmount {
			return nil
		}
		if _, err := s.call(ctx, token, "PATCH", fmt.Sprintf("https://billingbudgets.googleapis.com/v1/%v?updateMask=amount,notificationsRule", mine["name"]), body, p); err != nil {
			return err
		}
		msg := "Updated the spend report budget"
		if !sameTopic {
			msg += " to publish to " + topic
		}
		if !sameAmount {
			msg += fmt.Sprintf(" (%s %v/month)", currency, jsNum(in.MonthlyBudget))
		}
		steps = append(steps, msg)
		return nil
	}); err != nil {
		return nil, err
	}

	if in.SpendCap {
		if err := step("Spend cap", func() error {
			// The Gemini API's billing service id is looked up, never written down.
			services, err := s.all(ctx, token, "https://cloudbilling.googleapis.com/v1/services?pageSize=5000", "services", p)
			if err != nil {
				return err
			}
			gemini := ""
			for _, sv := range services {
				if sv["displayName"] == "Gemini API" {
					gemini = str(sv["name"])
					break
				}
			}
			if gemini == "" {
				return &googleError{`Cloud Billing lists no "Gemini API" service`, 404}
			}
			for _, b := range budgets {
				f := filter(b)
				if sameList(f["projects"], scope) && sameList(f["services"], []string{gemini}) && truthy(b["spendCap"]) {
					return nil
				}
			}
			// A spend cap must carry exactly 50/80/100% and project-level recipients, and cannot take a
			// Pub/Sub topic — which is why the report is a budget of its own.
			if _, err := s.call(ctx, token, "POST", bb, obj{
				"displayName": "StackBoard spend cap · " + p,
				"budgetFilter": obj{"projects": scope, "services": []string{gemini}, "creditTypesTreatment": "EXCLUDE_ALL_CREDITS",
					"calendarPeriod": "MONTH"},
				"amount":            amount,
				"thresholdRules":    []obj{{"thresholdPercent": 0.5}, {"thresholdPercent": 0.8}, {"thresholdPercent": 1}},
				"notificationsRule": obj{"enableProjectLevelRecipients": true},
				"spendCap":          obj{"inputState": "CONFIGURED"},
			}, p); err != nil {
				return err
			}
			steps = append(steps, fmt.Sprintf("Created a spend cap: Gemini pauses at %s %v/month", currency, jsNum(in.MonthlyBudget)))
			return nil
		}); err != nil {
			return nil, err
		}
	}

	// 7. The models this key can call — with the KEY alone, exactly how StackBoard will call the API.
	var models []any
	if err := step("List models", func() error {
		page := ""
		for {
			u := "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1000"
			if page != "" {
				u += "&pageToken=" + page
			}
			cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			req, _ := http.NewRequestWithContext(cctx, "GET", u, nil)
			req.Header.Set("x-goog-api-key", keyString) // a header, so the key never lands in a URL a log keeps
			res, err := s.client().Do(req)
			if err != nil {
				cancel()
				return err
			}
			var pg obj
			_ = json.NewDecoder(res.Body).Decode(&pg)
			res.Body.Close()
			cancel()
			if res.StatusCode < 200 || res.StatusCode > 299 {
				msg := fmt.Sprintf("HTTP %d", res.StatusCode)
				if e, ok := pg["error"].(obj); ok && str(e["message"]) != "" {
					msg = str(e["message"])
				}
				return &googleError{msg, res.StatusCode}
			}
			for _, m := range asList(pg["models"]) {
				if !slices.Contains(asAny(m["supportedGenerationMethods"]), any("generateContent")) {
					continue
				}
				display := jsString(m["name"])
				if d, ok := m["displayName"]; ok && d != nil {
					display = jsString(d)
				}
				models = append(models, settings.NewObj("name", display, "id", strings.TrimPrefix(jsString(m["name"]), "models/")))
			}
			if page = str(pg["nextPageToken"]); page == "" {
				return nil
			}
		}
	}); err != nil {
		return nil, err
	}

	// 8. StackBoard's side: the provider (an existing one pointed at Google is updated rather than
	// duplicated) and the connection the gauge reads.
	if models == nil {
		models = []any{}
	}
	providers, _ := settings.Clone(s.Store.Get().Lookup("providers")).([]any)
	var provider *settings.Obj
	for _, x := range providers {
		o, ok := x.(*settings.Obj)
		if !ok {
			continue
		}
		env, _ := o.Get("env").(*settings.Obj)
		base := ""
		if env != nil {
			base = str(env.Get("OPENAI_BASE_URL"))
		}
		if agents.IsGeminiApiProvider(agents.Provider{Type: str(o.Get("type")), Env: map[string]string{"OPENAI_BASE_URL": base}}) {
			provider = o
			break
		}
	}
	if provider != nil {
		env, _ := provider.Get("env").(*settings.Obj)
		if env == nil {
			env = settings.NewObj()
			provider.Set("env", env)
		}
		env.Set("OPENAI_API_KEY", keyString)
		provider.Set("models", models)
	} else {
		provider = settings.NewObj("id", "google-ai-studio", "label", "Google AI Studio", "type", "openai-api",
			"env", settings.NewObj("OPENAI_BASE_URL", openAICompatBase, "OPENAI_API_KEY", keyString), "models", models)
		providers = append(providers, provider)
		steps = append(steps, "Added the Google AI Studio provider — pick its models on the Launchers tab")
	}
	if providers == nil {
		providers = []any{}
	}
	if _, err := s.Store.Update(settings.NewObj("providers", providers, "gemini", settings.NewObj(
		"gcloud_account", in.Account, "project", p, "billing_account", billing, "spend_report", subscription))); err != nil {
		return nil, err
	}
	return &ConnectResult{Project: p, BillingAccount: billing, Currency: currency, ProviderID: str(provider.Get("id")),
		Models: len(models), SpendReport: subscription, Steps: steps}, nil
}

func asAny(v any) []any { a, _ := v.([]any); return a }

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	}
	return true
}

// jsString is String(v) for the JSON values Google answers (a projectNumber arrives as a string).
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "undefined"
	case string:
		return x
	case float64:
		return fmt.Sprint(jsNum(x))
	}
	return fmt.Sprint(v)
}

// jsNum prints a number as JavaScript does for the values here (10 → "10", 12.5 → "12.5").
func jsNum(f float64) any {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return int64(f)
	}
	return f
}

// Register mounts the three routes.
func Register(mux *http.ServeMux, s *Service) {
	mux.HandleFunc("POST /api/v2/google-ai-studio/sign-in", api.Handle(func(r *http.Request) (any, error) {
		return s.SignIn(r.Context())
	}))
	mux.HandleFunc("GET /api/v2/google-ai-studio/options", api.Handle(func(r *http.Request) (any, error) {
		var account *string
		if v, ok := r.URL.Query()["account"]; ok {
			account = &v[0]
		}
		return s.Options(r.Context(), account)
	}))
	mux.HandleFunc("POST /api/v2/google-ai-studio/connect", api.Handle(func(r *http.Request) (any, error) {
		var in ConnectInput
		if err := api.ReadJSON(r, &in); err != nil {
			return nil, err
		}
		return s.Connect(r.Context(), in)
	}))
}
