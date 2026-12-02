// The Go extension TestGoExtension installs: one of each thing the SDK registers. The test writes its
// go.mod, pointing the SDK at this checkout's extension/ module.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Ppvnx/StackBoard_Server/extension"
)

func main() {
	extension.Run(func(h *extension.Host) error {
		h.Page("home", func(context.Context, map[string]any) (any, error) {
			greeting, _ := h.Config()["greeting"].(string)
			if greeting == "" {
				greeting = "hello"
			}
			return []map[string]any{{"type": "markdown", "body": "# " + greeting, "extra": 1}}, nil
		})
		h.Route("POST", "self", func(context.Context, extension.Request) (any, error) {
			if err := h.SetConfig(map[string]any{"greeting": "self"}); err != nil {
				return nil, err
			}
			return h.Config(), nil
		})
		var mu sync.Mutex
		seen := ""
		h.On("extension.changed", func(_ string, payload json.RawMessage) {
			var p struct{ ID string }
			_ = json.Unmarshal(payload, &p)
			mu.Lock()
			seen = p.ID
			mu.Unlock()
		})
		h.Route("GET", "seen", func(context.Context, extension.Request) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			return map[string]string{"seen": seen}, nil
		})
		h.Route("POST", "die", func(context.Context, extension.Request) (any, error) {
			go func() { time.Sleep(20 * time.Millisecond); os.Exit(3) }()
			return nil, nil
		})
		h.Route("POST", "notify", func(context.Context, extension.Request) (any, error) {
			h.Notify(extension.Notification{Title: "hi from go", Once: "hi"})
			return nil, nil
		})
		h.Route("GET", "typed", func(context.Context, extension.Request) (any, error) {
			return nil, extension.HTTPError("conflict", "busy")
		})
		h.Check("ok", "OK", func(context.Context) (any, error) { return map[string]any{"ok": true, "detail": "fine"}, nil })
		h.Job("tick", "Tick", "0 0 1 1 *", func(_ context.Context, log func(string)) error {
			log("ticked")
			return nil
		})
		h.Tool("boom", "d", map[string]extension.ToolInput{"x": {Type: "string", Required: true}},
			func(context.Context, map[string]any) (string, error) { return "", errors.New("nope") })
		h.OnConfig(func(next, prev map[string]any) error {
			if next["greeting"] == "refuse" {
				return extension.HTTPError("invalid_request", "no")
			}
			return nil
		})
		h.OnDisable(func(context.Context) { h.Notify(extension.Notification{Title: "disabled"}) })
		fmt.Println("loaded, on stdout, which is the protocol")
		return nil
	})
}
