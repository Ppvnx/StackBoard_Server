package usage

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// creditRe is one credit row of AI Studio's GCP Credits dialog, whitespace folded:
// "Expires: Nov 7, 2027 CA$4.32 of CA$14.05 available" (the expiry may be missing).
var creditRe = regexp.MustCompile(`(?:Expires: (.+?) )?([^\s\d]*)([\d,]+(?:\.\d+)?) of ([^\s\d]*)([\d,]+(?:\.\d+)?) available`)

// GeminiCreditSeat is the Google AI Studio gauge: ONE bar over every Gemini-eligible credit on the
// connected billing account, filling as it is spent, read off the dialog text googleai.Service.Credits
// returns; its detail is the credit that expires next with money left ("CA$3.67 expires Nov 7, 2027").
// "" with no error is no seat (off, or not connected); an error is a seat that says why.
// ponytail: sums the rows as one currency, which a billing account is.
func GeminiCreditSeat(text string, err error) []Seat {
	seat := Seat{ID: "gemini:credits", Label: "Google AI Studio", Buckets: []Bucket{}}
	if err != nil {
		why := err.Error()
		seat.Reason = &why
		return []Seat{seat}
	}
	if text == "" {
		return []Seat{}
	}
	num := func(s string) float64 { n, _ := strconv.ParseFloat(strings.ReplaceAll(s, ",", ""), 64); return n }
	money := func(cur string, n float64) string { return cur + strconv.FormatFloat(n, 'f', 2, 64) }
	var cur string
	var left, total float64
	var next time.Time
	var detail *string
	for _, m := range creditRe.FindAllStringSubmatch(strings.Join(strings.Fields(text), " "), -1) {
		l := num(m[3])
		cur, left, total = m[2], left+l, total+num(m[5])
		if at, err := time.Parse("Jan 2, 2006", m[1]); err == nil && l > 0 && (detail == nil || at.Before(next)) {
			d := m[2] + m[3] + " expires " + m[1]
			next, detail = at, &d
		}
	}
	if total == 0 {
		why := "no Gemini-eligible credits on the connected billing account"
		seat.Reason = &why
		return []Seat{seat}
	}
	seat.Available = true
	seat.Buckets = []Bucket{{ID: "credits", Label: money(cur, left) + " left of " + money(cur, total),
		Utilization: math.Max(0, math.Min(100, (total-left)/total*100)), Detail: detail}}
	return []Seat{seat}
}
