package soundassets

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Every id the client names (kSounds in flutter_client/lib/ui/sounds.dart) answers as audio.
func TestServesEverySound(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux)
	for _, id := range []string{"chime", "ping", "pulse", "alert"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/sounds/"+id+".wav", nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("/sounds/%s.wav: %d (%d bytes)", id, rec.Code, rec.Body.Len())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "audio/wav" && ct != "audio/x-wav" && ct != "audio/wave" {
			t.Fatalf("/sounds/%s.wav: content-type %q", id, ct)
		}
	}
}
