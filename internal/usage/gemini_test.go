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
	if b.Label != "CA$4.32 left of CA$14.05" || *b.Detail != "Expires Nov 7, 2027" || b.Utilization < 69.2 || b.Utilization > 69.3 {
		t.Fatalf("%+v %s", b, *b.Detail)
	}

	// A second credit with no expiry and a grouped total keeps its own bar, and its label is the money alone.
	two := GeminiCreditSeat(dialog+"\nTrial credit\n$0.00\nof $1,000\navailable", nil)[0].Buckets
	if len(two) != 2 || two[1].Label != "$0.00 left of $1,000" || two[1].Utilization != 100 || two[1].Detail != nil {
		t.Fatalf("%+v", two)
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
