package usage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Ppvnx/StackBoard_Server/internal/agents"
	"github.com/Ppvnx/StackBoard_Server/internal/harness/agy"
)

// Two agy logins (each its own HOME) read once per provider; a third provider on the first login's
// account folds into it; a full Gemini window on one login moves a waterfall onto the other.
func TestAgyUsagePerProviderDrivesWaterfall(t *testing.T) {
	if got := agy.ParseSignedInAs("Error: not signed in; run 'agy login' to sign in"); got != "" {
		t.Fatalf("signed out = %q", got)
	}
	if runtime.GOOS == "windows" {
		t.Skip("fake agy is a shell script")
	}
	dir := t.TempDir()
	t.Setenv("STACKBOARD_DB", filepath.Join(dir, "db.sqlite"))
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	// The fake answers from $HOME: "full" has spent its Gemini 5-hour window.
	script := "#!/bin/sh\n[ \"$1\" = login ] && { echo \"Signed in as $(cat \"$HOME/account\") (Google OAuth).\"; exit 0; }\n" +
		"left=100; [ -f \"$HOME/full\" ] && left=0\n" +
		"printf 'Gemini Models\\tFive Hour Limit Remaining\\t%s%%\\t2099-01-01T00:00:00Z\\n' $left\n" +
		"printf 'Claude and GPT models\\tFive Hour Limit Remaining\\t100%%\\t2099-01-01T00:00:00Z\\n'\n"
	_ = os.WriteFile(filepath.Join(bin, "agy"), []byte(script), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := func(name, email string, full bool) string {
		h := filepath.Join(dir, name)
		_ = os.MkdirAll(h, 0o755)
		_ = os.WriteFile(filepath.Join(h, "account"), []byte(email), 0o644)
		if full {
			_ = os.WriteFile(filepath.Join(h, "full"), nil, 0o644)
		}
		return h
	}
	leo, alix := home("leo", "leo@example.invalid", true), home("alix", "alix@example.invalid", false)
	doc := `{"providers":[
	  {"id":"leo","label":"Antigravity (leo)","short_name":"Leo","type":"agy","env":{"HOME":"` + leo + `"}},
	  {"id":"alix","label":"Alix","type":"agy","env":{"HOME":"` + alix + `"}},
	  {"id":"alix2","label":"Alix again","type":"agy","env":{"HOME":"` + alix + `"}}],
	 "launchers":[
	  {"name":"agy-leo","provider":"leo","cmd":"agy"},
	  {"name":"agy-alix","provider":"alix","cmd":"agy"},
	  {"name":"waterfall-neon","waterfall":["agy-leo","agy-alix"]}]}`
	st := settingsFrom(t, doc)
	s := &Service{Settings: st.Get}
	snap := s.Refresh(context.Background(), false)

	var ids []string
	for _, seat := range snap.Antigravity {
		ids = append(ids, seat.ID)
	}
	want := []string{"antigravity:leo:gemini-models", "antigravity:leo:claude-and-gpt-models",
		"antigravity:alix:gemini-models", "antigravity:alix:claude-and-gpt-models"}
	if len(ids) != len(want) {
		t.Fatalf("seats %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("seats %v, want %v", ids, want)
		}
	}
	if snap.Antigravity[0].Label != "Gemini Models (leo@example.invalid)" {
		t.Fatalf("label %q: the account comes from `agy login --status`", snap.Antigravity[0].Label)
	}
	if p := snap.Antigravity[0].Provider; p == nil || *p != "Leo" {
		t.Fatalf("leo's seat names its provider by short name: %v", p)
	}
	if p := snap.Antigravity[2].Provider; p != nil {
		t.Fatalf("a provider with no short name names none (the rail falls back to the plan): %v", *p)
	}
	if b, ok := s.SeatUsage("provider:leo"); !ok || b["session"] != 100 {
		t.Fatalf("leo's Gemini seat: %v %v", b, ok)
	}
	if b, ok := s.SeatUsage("provider:alix2"); !ok || b["session"] != 0 {
		t.Fatalf("alix2 shares alix's account, so its seat: %v %v", b, ok)
	}

	as, err := agents.ParseSettings([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	agents.SetSeatUsage(s.SeatUsage)
	defer agents.SetSeatUsage(nil)
	if m := as.WaterfallMember("waterfall-neon"); m == nil || m.Name != "agy-alix" {
		t.Fatalf("waterfall-neon = %v, want agy-alix (leo's Gemini window is full)", m)
	}
}
