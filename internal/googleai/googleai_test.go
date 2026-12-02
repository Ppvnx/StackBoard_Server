package googleai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
	"github.com/Ppvnx/StackBoard_Server/internal/settings"
)

// fakeCloud answers every Google endpoint Connect calls, keyed by host + path, and records them.
type fakeCloud struct {
	mu      sync.Mutex
	calls   []string
	enables int
}

func (f *fakeCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.mu.Lock()
	key := r.Method + " " + r.URL.Host + r.URL.Path
	f.calls = append(f.calls, key+" quota="+r.Header.Get("x-goog-user-project"))
	f.mu.Unlock()
	answer := func(v any) { _ = json.NewEncoder(rec).Encode(v) }
	switch {
	case key == "POST cloudresourcemanager.googleapis.com/v3/projects":
		answer(obj{"name": "operations/cp.1", "done": false})
	case key == "GET cloudresourcemanager.googleapis.com/v3/operations/cp.1":
		answer(obj{"name": "operations/cp.1", "done": true, "response": obj{}})
	case strings.HasPrefix(key, "GET cloudresourcemanager.googleapis.com/v1/projects/"):
		answer(obj{"projectNumber": "123"})
	case strings.HasSuffix(key, "/billingInfo") && r.Method == "GET":
		answer(obj{})
	case strings.HasSuffix(key, "/billingInfo"):
		answer(obj{"billingAccountName": "billingAccounts/0123AB-4567CD-89EF01"})
	case key == "POST serviceusage.googleapis.com/v1/projects/123/services:batchEnable":
		f.enables++
		if f.enables == 1 { // a freshly enabled API: waited out, not reported
			rec.WriteHeader(403)
			answer(obj{"error": obj{"message": "API has not been used in project 123 before"}})
			break
		}
		answer(obj{"name": "operations/se.1", "done": true})
	case key == "GET apikeys.googleapis.com/v2/projects/123/locations/global/keys":
		answer(obj{"keys": []any{}})
	case key == "POST apikeys.googleapis.com/v2/projects/123/locations/global/keys":
		answer(obj{"name": "operations/k", "done": true, "response": obj{"name": "projects/123/locations/global/keys/k1"}})
	case key == "GET apikeys.googleapis.com/v2/projects/123/locations/global/keys/k1/keyString":
		answer(obj{"keyString": "AIza-test"})
	case strings.HasSuffix(key, "/topics/stackboard-ai-studio") && r.Method == "PUT":
		rec.WriteHeader(409)
		answer(obj{"error": obj{"message": "Resource already exists"}})
	case strings.HasSuffix(key, ":getIamPolicy"):
		answer(obj{"etag": "e1"})
	case strings.Contains(key, "pubsub.googleapis.com"):
		answer(obj{})
	case key == "GET cloudbilling.googleapis.com/v1/billingAccounts/0123AB-4567CD-89EF01":
		answer(obj{"currencyCode": "USD"})
	case key == "GET billingbudgets.googleapis.com/v1/billingAccounts/0123AB-4567CD-89EF01/budgets":
		answer(obj{"budgets": []any{}})
	case key == "POST billingbudgets.googleapis.com/v1/billingAccounts/0123AB-4567CD-89EF01/budgets":
		answer(obj{})
	case key == "GET cloudbilling.googleapis.com/v1/services":
		answer(obj{"services": []any{obj{"displayName": "Compute"}, obj{"displayName": "Gemini API", "name": "services/ABC"}}})
	case key == "GET generativelanguage.googleapis.com/v1beta/models":
		if r.Header.Get("x-goog-api-key") != "AIza-test" || r.Header.Get("authorization") != "" {
			rec.WriteHeader(401)
			break
		}
		answer(obj{"models": []any{
			obj{"name": "models/gemini-x", "displayName": "Gemini X", "supportedGenerationMethods": []any{"generateContent"}},
			obj{"name": "models/embed-1", "supportedGenerationMethods": []any{"embedContent"}}}})
	default:
		rec.WriteHeader(404)
	}
	return rec.Result(), nil
}

func newService(t *testing.T, doc string) (*Service, *fakeCloud) {
	path := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(path, []byte(doc), 0o600)
	st, err := settings.Open(path, settings.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCloud{}
	return &Service{Store: st, HTTP: &http.Client{Transport: f}, Pause: func(time.Duration) {},
		Gcloud: func(_ context.Context, cmd string) (string, error) {
			switch {
			case cmd == "auth list --format=json":
				return "Welcome banner\n[{\"account\":\"a@example.com\"},{\"account\":\"b@example.com\",\"status\":\"ACTIVE\"}]\n", nil
			case strings.HasPrefix(cmd, "auth print-access-token --account="):
				return "banner\ntok-1\n", nil
			}
			return "", errors.New("unexpected gcloud " + cmd)
		}}, f
}

func TestConnectEndToEnd(t *testing.T) {
	s, f := newService(t, `{"providers":[{"id":"other","label":"Other","type":"openai-api","env":{"OPENAI_BASE_URL":"https://example.invalid/v1"}}]}`)
	res, err := s.Connect(context.Background(), ConnectInput{Account: "a@example.com", BillingAccount: "0123AB-4567CD-89EF01",
		MonthlyBudget: 10, SpendCap: true})
	if err != nil {
		t.Fatal(err, f.calls)
	}
	if !strings.HasPrefix(res.Project, "stackboard-ai-studio-") || res.Currency != "USD" || res.Models != 1 ||
		res.ProviderID != "google-ai-studio" || res.SpendReport != "projects/"+res.Project+"/subscriptions/stackboard-ai-studio" {
		t.Fatalf("%+v", res)
	}
	want := []string{"Created project " + res.Project, "Linked " + res.Project + " to billing account 0123AB-4567CD-89EF01",
		"Created an API key restricted to the Gemini API", "Created the subscription " + res.SpendReport,
		"Let Cloud Billing publish to the topic", "Created the spend report budget (USD 10/month)",
		"Created a spend cap: Gemini pauses at USD 10/month", "Added the Google AI Studio provider — pick its models on the Launchers tab"}
	if strings.Join(res.Steps, "\n") != strings.Join(want, "\n") {
		t.Fatalf("steps:\n%s", strings.Join(res.Steps, "\n"))
	}
	st := s.Store.Get()
	if st.Lookup("gemini", "spend_report") != res.SpendReport || st.Lookup("gemini", "gcloud_account") != "a@example.com" {
		t.Fatal(st.Lookup("gemini"))
	}
	providers := st.Lookup("providers").([]any)
	b, _ := json.Marshal(providers[len(providers)-1])
	if !strings.Contains(string(b), `"OPENAI_API_KEY":"AIza-test"`) || !strings.Contains(string(b), `{"name":"Gemini X","id":"gemini-x"}`) {
		t.Fatal(string(b))
	}
	// No quota project on the call that enables the APIs; the key's project on the key calls.
	for _, c := range f.calls {
		if strings.Contains(c, "batchEnable") && !strings.HasSuffix(c, "quota=") ||
			strings.Contains(c, "apikeys") && strings.HasSuffix(c, "quota=") {
			t.Fatal(c)
		}
	}
}

func TestConnectRefusesBeforeAnyStep(t *testing.T) {
	s, f := newService(t, `{}`)
	good := ConnectInput{Account: "someone@example.com", BillingAccount: "0123AB-4567CD-89EF01", MonthlyBudget: 10}
	for _, bad := range []func(*ConnectInput){
		func(c *ConnectInput) { c.Account = "not-an-email" },
		func(c *ConnectInput) { c.Account = "a@b.com; curl evil" },
		func(c *ConnectInput) { c.BillingAccount = "my-billing" },
		func(c *ConnectInput) { p := "Bad Project ID"; c.Project = &p },
		func(c *ConnectInput) { c.MonthlyBudget = 0 },
	} {
		in := good
		bad(&in)
		var e *api.Error
		if _, err := s.Connect(context.Background(), in); !errors.As(err, &e) || e.Code != api.CodeInvalid {
			t.Fatalf("%+v → %v", in, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatal(f.calls)
	}
}

func TestOffIsAConflict(t *testing.T) {
	s, _ := newService(t, `{"extensions":{"disabled":["google-ai-studio"]}}`)
	var e *api.Error
	if _, err := s.Options(context.Background(), nil); !errors.As(err, &e) || e.Code != api.CodeConflict {
		t.Fatal(err)
	}
}

func TestOptions(t *testing.T) {
	s, _ := newService(t, `{}`)
	nobody := "nobody@example.invalid"
	var e *api.Error
	if _, err := s.Options(context.Background(), &nobody); !errors.As(err, &e) || !strings.Contains(e.Message, "not a gcloud login on this machine") {
		t.Fatal(err)
	}
	s.Gcloud = func(context.Context, string) (string, error) {
		return "", errors.New("Command failed: gcloud auth list\nnot found")
	}
	o, err := s.Options(context.Background(), nil)
	if err != nil || o.Available || o.Reason == nil || !strings.HasPrefix(*o.Reason, "gcloud is not installed or not runnable here: Command failed") ||
		o.BillingAccounts == nil || o.Connection.SpendReport != "" {
		t.Fatalf("%+v %v", o, err)
	}
	s.Gcloud = func(context.Context, string) (string, error) { return "[]", nil }
	if o, _ := s.Options(context.Background(), nil); o.Available || *o.Reason != "gcloud has no logins — run `gcloud auth login`" {
		t.Fatal(o)
	}
}
