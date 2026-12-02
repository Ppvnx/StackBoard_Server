package slack

import "testing"

// test/slack-rate.test.mjs, re-expressed: the pacing decision needs no network.

const history = "conversations.history"

var gap = 60_000 / RatePerMin[history] // 1200 ms at 50/min

func TestMethodOf(t *testing.T) {
	if got := MethodOf("https://slack.com/api/conversations.history?channel=C1"); got != history {
		t.Fatal(got)
	}
	if got := MethodOf("https://slack.com/api/chat.postMessage"); got != "chat.postMessage" {
		t.Fatal(got)
	}
}

func TestClaimSlotSpacesAndDistinguishesClaimers(t *testing.T) {
	st := map[string]float64{}
	for i, want := range []float64{0, gap, 2 * gap} { // claimed BEFORE the wait: distinct slots
		if got := ClaimSlot(st, history, 1_000_000); got != want {
			t.Fatalf("claim %d: %v, want %v", i, got, want)
		}
	}
}

func TestClaimSlotHoldsTheDMSweepUnderTheLimit(t *testing.T) {
	st := map[string]float64{}
	var last float64
	for i := 0; i < 418; i++ {
		last = ClaimSlot(st, history, 3_000_000)
	}
	if perMin := 418 / ((last + gap) / 60_000); perMin > RatePerMin[history] {
		t.Fatalf("paced to %.1f/min", perMin)
	}
}

func TestClaimSlotBudgetsPerMethodAndBanksNoCredit(t *testing.T) {
	st := map[string]float64{}
	ClaimSlot(st, history, 4_000_000)
	if ClaimSlot(st, "search.messages", 4_000_000) != 0 || ClaimSlot(st, "unknown.method", 4_000_000) != 0 {
		t.Fatal("a different method has its own budget")
	}
	if got := ClaimSlot(st, "unknown.method", 4_000_000); got != 60_000/DefaultRatePerMin {
		t.Fatalf("an unlisted method paces at Tier 2: %v", got)
	}
	st = map[string]float64{}
	ClaimSlot(st, history, 5_000_000)
	later := 5_000_000.0 + 3_600_000
	if ClaimSlot(st, history, later) != 0 || ClaimSlot(st, history, later) != gap {
		t.Fatal("an hour of quiet buys ONE immediate call")
	}
}

func TestBackoffPushesTheWholeMethod(t *testing.T) {
	st := map[string]float64{}
	ClaimSlot(st, history, 6_000_000)
	if got := Backoff(st, history, "10", 6_000_000); got != 10_250 {
		t.Fatal(got)
	}
	if got := ClaimSlot(st, history, 6_000_000); got != 10_000+gap {
		t.Fatal(got)
	}
	for _, h := range []string{"", "garbage", "0"} {
		if got := Backoff(map[string]float64{}, history, h, 7_000_000); got != 1_250 {
			t.Fatalf("%q: %v", h, got)
		}
	}
}
