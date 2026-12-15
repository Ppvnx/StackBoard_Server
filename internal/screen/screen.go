// Package screen mirrors the host Mac's main display: GET /api/v2/screen answers one JPEG of it, which
// the client's BBot ▸ Screen tab polls — so the user can watch what BBot does there with computer use.
package screen

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// Register mounts GET /api/v2/screen.
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/screen", func(w http.ResponseWriter, r *http.Request) {
		if runtime.GOOS != "darwin" {
			api.WriteError(w, api.NotFound("a screen to mirror on "+runtime.GOOS))
			return
		}
		// The panel drops into Deep Idle ~20 s after the last real input and a capture of it is black;
		// declaring user activity per frame keeps it lit while someone is watching.
		if wake := exec.Command("caffeinate", "-u", "-t", "2"); wake.Start() == nil {
			go func() { _ = wake.Wait() }()
		}
		// ponytail: one full-resolution capture per request (~0.15 s, ~600 KB on a Retina panel); a shared
		// latest frame or a downscale when several viewers or a slow link make that hurt.
		jpg, err := capture(r)
		if err != nil {
			api.WriteError(w, fmt.Errorf("screencapture: %v (does the host have Screen Recording permission?)", err))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(jpg)
	})
}

// capture is one JPEG of the main display. screencapture will not write to a pipe, hence the file.
func capture(r *http.Request) ([]byte, error) {
	f, err := os.CreateTemp("", "stackboard-screen-*.jpg")
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	defer os.Remove(f.Name())
	if out, err := exec.CommandContext(r.Context(), "/usr/sbin/screencapture", "-x", "-t", "jpg", f.Name()).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%v %s", err, out)
	}
	jpg, err := os.ReadFile(f.Name())
	if err == nil && len(jpg) == 0 {
		err = fmt.Errorf("an empty capture")
	}
	return jpg, err
}
