package columns

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestColumns(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v2/columns", nil))
	// What the TS route answers (test/api-v2/tasks.test.mjs pins the order and the live flags).
	want := `{"items":[{"id":"backlog","live":false},{"id":"in_progress","live":true},` +
		`{"id":"awaiting_feedback","live":true},{"id":"in_review","live":false},{"id":"pending_done","live":false},` +
		`{"id":"awaiting_user_action","live":true},{"id":"blocked","live":false},{"id":"in_testing","live":true},` +
		`{"id":"done","live":false},{"id":"obsolete","live":false}]}`
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if !Valid("blocked") || Valid("epics") {
		t.Error("Valid")
	}
}
