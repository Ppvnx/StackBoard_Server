package usage

import (
	"testing"
	"time"
)

func TestMoney(t *testing.T) {
	for _, c := range []struct {
		n    float64
		cur  string
		want string
	}{
		{0.42, "CAD", "CA$0.42"}, {11, "CAD", "CA$11.00"}, {3, "EUR", "€3.00"}, {20, "USD", "$20.00"},
		{-0.125, "USD", "-$0.13"}, {1234567.005, "USD", "$1,234,567.01"}, {1234.5, "JPY", "¥1,235"},
		{-0.125, "CHF", "-CHF 0.13"}, {1234567.005, "BHD", "BHD 1,234,567.005"}, {999.995, "USD", "$1,000.00"},
	} {
		if got := Money(c.n, c.cur); got != c.want {
			t.Errorf("Money(%v, %s) = %q, want %q", c.n, c.cur, got, c.want)
		}
	}
}

// Mirrors test/gemini-credits.test.mjs.
func TestGeminiCreditSeat(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 11, 8, 15, 0, 0, 0, loc)
	month, next := time.Date(2026, 11, 1, 0, 0, 0, 0, loc), time.Date(2026, 12, 1, 0, 0, 0, 0, loc)
	at := float64(time.Date(2026, 11, 8, 9, 30, 0, 0, loc).UnixMilli())
	report := &SpendReport{Cost: 0.42, Budget: 11, Currency: "CAD", IntervalStartMs: float64(month.UnixMilli()), At: at}
	var asked []int64
	spend := func(v float64) func(int64) float64 {
		return func(from int64) float64 { asked = append(asked, from); return v }
	}
	if len(GeminiCreditSeat(false, report, spend(0), now, month, next)) != 0 {
		t.Fatal("no connection, no seat")
	}
	s := GeminiCreditSeat(true, report, spend(0.001), now, month, next)
	b := s[0].Buckets[0]
	if s[0].Label != "Google AI Studio" || b.Label != "CA$0.42 of CA$11.00" || *b.Detail != "Google 9:30 AM" || *b.ResetsAt != next.UnixMilli() {
		t.Fatalf("%+v %s", b, *b.Detail)
	}
	asked = nil
	b = GeminiCreditSeat(true, report, spend(0.03), now, month, next)[0].Buckets[0]
	if *b.Detail != "Google 9:30 AM + ~$0.03 since" || asked[0] != int64(at) {
		t.Fatal(*b.Detail, asked)
	}
	yesterday := float64(time.Date(2026, 11, 7, 18, 5, 0, 0, loc).UnixMilli())
	r2 := *report
	r2.At = yesterday
	if b = GeminiCreditSeat(true, &r2, spend(0), now, month, next)[0].Buckets[0]; *b.Detail != "Google Nov 7, 6:05 PM" {
		t.Fatal(*b.Detail)
	}
	old := *report
	old.IntervalStartMs = float64(time.Date(2026, 10, 1, 0, 0, 0, 0, loc).UnixMilli())
	asked = nil
	b = GeminiCreditSeat(true, &old, spend(0.08), now, month, next)[0].Buckets[0]
	if b.Label != "~$0.08 this month" || b.Utilization != 0 || *b.Detail != "estimate · waiting for Google's first report" || asked[0] != month.UnixMilli() {
		t.Fatal(b.Label, *b.Detail, asked)
	}
	over := *report
	over.Cost = 12.5
	if b = GeminiCreditSeat(true, &over, spend(0), now, month, next)[0].Buckets[0]; b.Utilization != 100 || b.Label != "CA$12.50 of CA$11.00" {
		t.Fatal(b)
	}
}
