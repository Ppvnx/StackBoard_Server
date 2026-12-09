package usage

import (
	"errors"
	"testing"
)

// dialog is AI Studio's GCP Credits dialog as innerText read it on 2026-12-02.
const dialog = "GCP Credits\nclose\nCA$4.32\nCREDITS\nEligible (1)\nOther (0)\nName\n\t\nExpires at\n\t\nBalance\n" +
	"Google Developer Program premium benefit - CREDIT_TYPE_MONTHLY\nExpires: Nov 7, 2027\nCA$4.32\nof CA$14.05\navailable\n" +
	"View in Cloud Console\nopen_in_new"

func TestGeminiCreditSeat(t *testing.T) {
	s := GeminiCreditSeat(dialog, nil)
	if len(s) != 1 || !s[0].Available || len(s[0].Buckets) != 1 {
		t.Fatalf("%+v", s)
	}
	b := s[0].Buckets[0]
	if b.Label != "CA$4.32 left of CA$14.05" || *b.Detail != "CA$4.32 expires Nov 7, 2027" || b.Utilization < 69.2 || b.Utilization > 69.3 {
		t.Fatalf("%+v %s", b, *b.Detail)
	}

	// Several credits are ONE bar; the detail is the soonest expiry with money left, never a spent or
	// undated one.
	more := "\nLater\nExpires: Dec 7, 2027\nCA$14.25\nof CA$14.25\navailable" +
		"\nSpent\nExpires: Jan 1, 2027\nCA$0.00\nof CA$5.00\navailable\nUndated\nCA$1,000.00\nof CA$1,000.00\navailable"
	one := GeminiCreditSeat(dialog+more, nil)[0].Buckets
	if len(one) != 1 || one[0].Label != "CA$1018.57 left of CA$1033.30" || *one[0].Detail != "CA$4.32 expires Nov 7, 2027" {
		t.Fatalf("%+v", one)
	}

	if n := len(GeminiCreditSeat("", nil)); n != 0 {
		t.Fatal("off or not connected is no seat")
	}
	if s := GeminiCreditSeat("", errors.New("lapsed")); s[0].Available || *s[0].Reason != "lapsed" {
		t.Fatalf("%+v", s)
	}
	if s := GeminiCreditSeat("GCP Credits\nEligible (0)\nOther (0)", nil); s[0].Available || s[0].Reason == nil {
		t.Fatalf("%+v", s)
	}
}
