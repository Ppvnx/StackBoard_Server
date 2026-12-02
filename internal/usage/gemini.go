package usage

import (
	"math"
	"strconv"
	"strings"
	"time"
)

const dayMs = 86_400_000

// Money is Intl.NumberFormat("en-US", {style: "currency", currency}).format(n): the en-US symbol (or
// the code and a no-break space), grouped digits, the currency's fraction digits, rounded half away
// from zero on the shortest decimal (as ICU does).
func Money(n float64, currency string) string {
	c, ok := currencies[strings.ToUpper(currency)]
	if !ok {
		c.prefix, c.digits = strings.ToUpper(currency)+" ", 2
	}
	sign := ""
	if n < 0 || (n == 0 && math.Signbit(n)) {
		sign, n = "-", -n
	}
	whole, frac := roundHalfUp(strconv.FormatFloat(n, 'f', -1, 64), c.digits)
	var b strings.Builder
	for i, d := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	if c.digits > 0 {
		b.WriteString("." + frac)
	}
	return sign + c.prefix + b.String()
}

// roundHalfUp rounds a plain decimal string to digits places, half away from zero.
func roundHalfUp(s string, digits int) (whole, frac string) {
	whole, frac, _ = strings.Cut(s, ".")
	frac += strings.Repeat("0", digits+1)
	up := frac[digits] >= '5'
	all := []byte(whole + frac[:digits])
	if up {
		i := len(all) - 1
		for ; i >= 0; i-- {
			if all[i] == '9' {
				all[i] = '0'
				continue
			}
			all[i]++
			break
		}
		if i < 0 {
			all = append([]byte{'1'}, all...)
		}
	}
	return string(all[:len(all)-digits]), string(all[len(all)-digits:])
}

// GeminiCreditSeat is gemini_credits.mjs geminiCreditSeat: zero or one seat, Google's spend against
// Google's budget in Google's currency (only THIS month's report counts — a day of slack for Google's
// Pacific month), plus StackBoard's own list-price estimate of the calls since, labelled as one.
func GeminiCreditSeat(connected bool, report *SpendReport, spendSince func(fromMs int64) float64, now, monthStart, nextMonth time.Time) []Seat {
	if !connected {
		return []Seat{}
	}
	ms := monthStart.UnixMilli()
	var google *SpendReport
	if report != nil && report.IntervalStartMs >= float64(ms-dayMs) && report.IntervalStartMs < float64(nextMonth.UnixMilli()) {
		google = report
	}
	usd := func(n float64) string { return "~" + Money(n, "USD") }
	when := func(at float64) string {
		d := time.UnixMilli(int64(at)).In(now.Location())
		t := d.Format("3:04 PM")
		if d.Format("2006-01-02") == now.Format("2006-01-02") {
			return t
		}
		return d.Format("Jan 2") + ", " + t
	}
	from := ms
	if google != nil {
		from = int64(google.At)
	}
	sinceUSD := spendSince(from)
	since := ""
	if sinceUSD >= 0.005 {
		since = " + " + usd(sinceUSD) + " since"
	}
	b := Bucket{ID: "monthly"}
	if google != nil {
		b.Label = Money(google.Cost, google.Currency) + " of " + Money(google.Budget, google.Currency)
		if google.Budget > 0 {
			b.Utilization = math.Min(100, google.Cost/google.Budget*100)
		}
		d := "Google " + when(google.At) + since
		b.Detail = &d
	} else {
		b.Label = usd(sinceUSD) + " this month"
		d := "estimate · waiting for Google's first report"
		b.Detail = &d
	}
	reset := nextMonth.UnixMilli()
	b.ResetsAt = &reset
	return []Seat{{ID: "gemini:credits", Label: "Google AI Studio", Available: true, Buckets: []Bucket{b}}}
}
