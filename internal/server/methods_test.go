package server

import (
	"net/http/httptest"
	"testing"
)

// Standalone, a wrong method on a path Go serves is Next's 405 (no body) with an Allow header —
// not the 404 an unported path gets. With an upstream it is still forwarded (TS may have the method).
func TestWrongMethodIs405(t *testing.T) {
	isolate(t)
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("DELETE", "/api/v2/healthz", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 405 || rec.Header().Get("Allow") != "GET, HEAD" || rec.Body.Len() != 0 {
		t.Fatalf("DELETE healthz = %d allow=%q body=%q", rec.Code, rec.Header().Get("Allow"), rec.Body.String())
	}
	if code, _ := do(h, "DELETE", "/api/v2/nowhere", "127.0.0.1:5000", ""); code != 404 {
		t.Fatalf("an unknown path stays a 404, got %d", code)
	}
	if code, _ := do(h, "DELETE", "/api/v2/healthz", "192.0.2.7:5000", ""); code != 401 {
		t.Fatalf("the gate answers before the 405, got %d", code)
	}
}
