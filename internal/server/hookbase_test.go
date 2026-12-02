package server

import "testing"

func TestHookBaseURL(t *testing.T) {
	t.Setenv("STACKBOARD_HOOK_URL", "")
	t.Setenv("PORT", "")
	for addr, want := range map[string]string{
		":8442":          "http://localhost:8442",
		"0.0.0.0:9000":   "http://localhost:9000",
		"[::]:9001":      "http://localhost:9001",
		"127.0.0.1:8452": "http://127.0.0.1:8452",
		"[::1]:8453":     "http://[::1]:8453",
		"garbage":        "http://localhost:8442",
	} {
		if got := HookBaseURL(addr); got != want {
			t.Errorf("%s → %s, want %s", addr, got, want)
		}
	}
	t.Setenv("STACKBOARD_HOOK_URL", "http://tunnel:1")
	if HookBaseURL(":8442") != "http://tunnel:1" {
		t.Error("an explicit STACKBOARD_HOOK_URL wins")
	}
}
