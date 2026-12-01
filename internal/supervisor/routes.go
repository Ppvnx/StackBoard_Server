package supervisor

import (
	"encoding/json"
	"log"
	"net/http"
	"runtime"
	"time"

	"github.com/Ppvnx/StackBoard_Server/internal/api"
)

// flush is how long a restart waits after answering, so the response leaves before the worker dies.
const flush = 250 * time.Millisecond

// fire asks the supervisor to recycle the worker, after the flush.
func fire(t Trigger, pid int) {
	time.AfterFunc(flush, func() {
		if t.Kind == "signal" {
			_ = signalRestart(pid) // supervisor already gone: nothing to restart
			return
		}
		// The channel branch has no pid to find: liveness is the connect itself, after the response.
		if err := RequestRestart(t.Channel); err != nil {
			log.Printf("[restart] could not reach the supervisor on %s: %v", t.Channel, err)
		}
	})
}

// Register mounts POST /api/restart (legacy, kept for curl) and POST /api/v2/host/restart for a host
// whose public port is port (it names the Windows pipe).
func Register(mux *http.ServeMux, port string) {
	mux.HandleFunc("POST /api/restart", func(w http.ResponseWriter, r *http.Request) {
		t := ResolveTrigger(runtime.GOOS, port)
		pid := supervisor()
		if t.Kind == "signal" && pid == 0 {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false,
				"error": "no supervisor in the process tree — restart is only available under `stackboard start` (stackboard serve)"})
			return
		}
		fire(t, pid)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "restarting StackBoard — back in a few seconds"})
	})

	mux.HandleFunc("POST /api/v2/host/restart", api.Handle(func(r *http.Request) (any, error) {
		var body any
		if err := api.ReadJSON(r, &body); err != nil {
			return nil, err
		}
		obj, ok := body.(map[string]any)
		if !ok {
			return nil, invalid("", "Invalid input: expected object, received "+typeName(body))
		}
		dryRun := false
		if v, present := obj["dry_run"]; present {
			b, ok := v.(bool)
			if !ok {
				return nil, invalid("dry_run", "Invalid input: expected boolean, received "+typeName(v))
			}
			dryRun = b
		}
		t := ResolveTrigger(runtime.GOOS, port)
		pid := supervisor()
		supervised := t.Kind == "channel" || pid != 0
		if dryRun || !supervised {
			return map[string]any{"trigger": t.Kind, "supervised": supervised, "restarting": false}, nil
		}
		fire(t, pid)
		return map[string]any{"trigger": t.Kind, "supervised": supervised, "restarting": true}, nil
	}))
}

func invalid(path, msg string) error {
	return api.Invalid("request body failed validation", []map[string]string{{"path": path, "message": msg}})
}

// typeName is zod's name for a decoded JSON value's type.
func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

// writeJSON is NextResponse.json: compact, no trailing newline.
func writeJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}
