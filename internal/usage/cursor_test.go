package usage

import "testing"

// enterprise is cursor.com/api/usage-summary for a team-plan seat as read on 2026-12-18.
const enterprise = `{"billingCycleStart":"2026-12-01T00:00:00.000Z","billingCycleEnd":"2027-01-01T00:00:00.000Z",
"membershipType":"enterprise","limitType":"team","isUnlimited":false,
"individualUsage":{"overall":{"enabled":true,"used":43,"limit":50000,"remaining":49957}},
"teamUsage":{"onDemand":{"enabled":true,"used":0,"limit":1000000,"remaining":1000000}}}`

func TestNormalizeCursor(t *testing.T) {
	s := NormalizeCursor([]byte(enterprise))
	if !s.Available || *s.Tier != "enterprise" || len(s.Buckets) != 1 {
		t.Fatalf("%+v", s)
	}
	b := s.Buckets[0]
	// The team's on-demand pool is everyone's, never this seat's.
	if b.ID != "monthly" || b.Utilization != 0.086 || *b.ResetsAt != 1798761600000 {
		t.Fatalf("%+v", b)
	}

	// An individual plan: Cursor's own percentage wins over used/limit, and an on-demand allowance with
	// no limit draws nothing.
	pro := `{"billingCycleEnd":"2027-01-01T00:00:00.000Z","membershipType":"pro","isUnlimited":false,
"individualUsage":{"plan":{"enabled":true,"used":1000,"limit":2000,"totalPercentUsed":61.5},
"onDemand":{"enabled":true,"used":0,"limit":null}}}`
	if b := NormalizeCursor([]byte(pro)).Buckets; len(b) != 1 || b[0].Utilization != 61.5 {
		t.Fatalf("%+v", b)
	}

	if s := NormalizeCursor([]byte(`{"isUnlimited":true,"individualUsage":{"plan":{"enabled":true,"used":1,"limit":2}}}`)); s.Available || s.Reason == nil {
		t.Fatalf("an unlimited plan has nothing to fill: %+v", s)
	}
	if s := NormalizeCursor([]byte(`<html>`)); s.Available || s.Reason == nil {
		t.Fatalf("%+v", s)
	}
}

func TestJwtSub(t *testing.T) {
	// {"sub":"auth0|user_1"}
	if got := jwtSub("x.eyJzdWIiOiJhdXRoMHx1c2VyXzEifQ.y"); got != "auth0|user_1" {
		t.Fatal(got)
	}
	if jwtSub("") != "" || jwtSub("not-a-jwt") != "" {
		t.Fatal("not a JWT has no subject")
	}
}
