//go:build conformance

package apiv2

// The v2 colab group: the Colab extension's Connect button.
//
// Connect opens a browser on the machine running the host, so the only POST exercised is the one
// this harness makes safe by construction: its settings carry no Google OAuth client, and Connect
// answers before opening anything.

import (
	"testing"

	. "github.com/Ppvnx/StackBoard_Server/conformance"
)

func TestColab(t *testing.T) {
	t.Run("POST /api/v2/colab/connect", func(t *testing.T) {
		t.Run("without a Google OAuth client, says where to add one instead of opening a browser", func(t *testing.T) {
			res := Do(t, "POST", "/api/v2/colab/connect", nil)
			Eq(t, res.Status, 200)
			Eq(t, res.JSON.Get("ok"), false)
			Match(t, res.JSON.Get("detail").Str(), `Settings → Google`)
		})

		t.Run("is what the colab extension's setup step calls, and the step gates it", func(t *testing.T) {
			colab := Get(t, "/api/v2/extensions").Get("items").ByID("colab")
			True(t, !colab.Null(), "colab is a bundled extension")
			Eq(t, colab.Get("setup", "action", "path"), "/api/v2/colab/connect")
			Eq(t, colab.Get("setup", "action", "method"), "POST")
			Eq(t, colab.Get("enabled"), false, "never connected = off")
			Eq(t, colab.Get("setup_pending"), true)
		})
	})

	t.Run("GET /api/google/oauth/callback — a Colab state", func(t *testing.T) {
		t.Run("that no Connect is waiting on writes nothing and says so", func(t *testing.T) {
			res := Do(t, "GET", "/api/google/oauth/callback?state=colab:forged&code=x", nil)
			Eq(t, res.Status, 400)
			Match(t, res.Text, `Colab was not connected[\s\S]*not started from StackBoard`)
		})
	})
}
