//go:build conformance

package apiv2

// The v2 notes group: create → list → patch → delete, over the live wire. A 2xx here IS the schema
// assertion — the route wrapper 500s on a miss.

import (
	"fmt"
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestNotes(t *testing.T) {
	t.Run("/api/v2/notes", func(t *testing.T) {
		t.Run("round-trips a note's text and drawing, and deletes it", func(t *testing.T) {
			stroke := J{"color": "red", "width": 0.01, "points": A{0.1, 0.2, 0.3, 0.4}}
			created := Do(t, "POST", "/api/v2/notes", J{"title": "Plan", "strokes": A{stroke}})
			Eq(t, created.Status, 200)
			Eq(t, created.JSON.Get("title"), "Plan")
			Eq(t, created.JSON.Get("body"), "")
			Eq(t, created.JSON.Get("strokes"), A{stroke})
			id := created.JSON.Get("id").Int()

			// Only what is sent changes: the drawing survives a text-only patch.
			patched := Do(t, "PATCH", fmt.Sprintf("/api/v2/notes/%d", id), J{"body": "buy milk"})
			Eq(t, patched.Status, 200)
			Eq(t, patched.JSON.Get("body"), "buy milk")
			Eq(t, patched.JSON.Get("title"), "Plan")
			Eq(t, patched.JSON.Get("strokes"), A{stroke})

			list := Do(t, "GET", "/api/v2/notes", nil)
			True(t, list.JSON.Get("items").Some(func(n V) bool {
				return n.Get("id").Is(id) && n.Get("body").Str() == "buy milk"
			}))

			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/notes/%d", id), nil).JSON, J{"deleted": true})
			Eq(t, Do(t, "DELETE", fmt.Sprintf("/api/v2/notes/%d", id), nil).Status, 404)
			Eq(t, Do(t, "PATCH", fmt.Sprintf("/api/v2/notes/%d", id), J{"body": "x"}).Status, 404)
		})

		t.Run("refuses a stroke with no colour", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/notes", J{"strokes": A{J{"width": 0.01, "points": A{}}}})
			Eq(t, res.Status, 400)
		})
	})
}
