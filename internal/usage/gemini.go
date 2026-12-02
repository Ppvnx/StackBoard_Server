package usage

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// creditRe is one credit row of AI Studio's GCP Credits dialog, whitespace folded:
// "Expires: Nov 7, 2027 CA$4.32 of CA$14.05 available" (the expiry may be missing).
var creditRe = regexp.MustCompile(`(?:Expires: (.+?) )?([^\s\d]*)([\d,]+(?:\.\d+)?) of ([^\s\d]*)([\d,]+(?:\.\d+)?) available`)

// GeminiCreditSeat is the Google AI Studio gauge: one bar per Gemini-eligible credit on the connected
// billing account, filling as it is spent, read off the dialog text googleai.Service.Credits returns.
// "" with no error is no seat (off, or not connected); an error is a seat that says why.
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
	for i, m := range creditRe.FindAllStringSubmatch(strings.Join(strings.Fields(text), " "), -1) {
		left, total := num(m[3]), num(m[5])
		b := Bucket{ID: fmt.Sprintf("credit-%d", i), Label: m[2] + m[3] + " left of " + m[4] + m[5]}
		if total > 0 {
			b.Utilization = math.Max(0, math.Min(100, (total-left)/total*100))
		}
		if m[1] != "" {
			d := "Expires " + m[1]
			b.Detail = &d
		}
		seat.Buckets = append(seat.Buckets, b)
	}
	if seat.Available = len(seat.Buckets) > 0; !seat.Available {
		why := "no Gemini-eligible credits on the connected billing account"
		seat.Reason = &why
	}
	return []Seat{seat}
}
