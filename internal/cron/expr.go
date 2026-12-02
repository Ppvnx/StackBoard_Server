package cron

// The cron expression — lib/cron_expr.ts. Pure. The 5-field `minute hour dom month dow` form, plus a
// 6-field form with a LEADING seconds field (a 5-field expression is a 6-field one with second fixed
// at 0). Each field takes `*`, steps, ranges, lists and stepped ranges. Matching is LOCAL time; dow is
// 0–7 with 0 and 7 both Sunday; when both day fields are restricted a match in EITHER fires.

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type parsed struct {
	second, minute, hour, dom, month, dow map[int]bool
	domStar, dowStar                      bool
}

var partRe = regexp.MustCompile(`^(\*|\d+(?:-\d+)?)(?:/(\d+))?$`)

func parseField(spec string, min, max int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, raw := range strings.Split(spec, ",") {
		part := strings.TrimSpace(raw)
		m := partRe.FindStringSubmatch(part)
		if m == nil {
			return nil, fmt.Errorf("invalid field %q", spec)
		}
		lo, hi := min, max
		if m[1] != "*" {
			r := strings.Split(m[1], "-")
			lo, _ = strconv.Atoi(r[0])
			hi = lo
			if len(r) > 1 {
				hi, _ = strconv.Atoi(r[1])
			}
		}
		step := 1
		if m[2] != "" {
			step, _ = strconv.Atoi(m[2])
		}
		if step < 1 {
			return nil, fmt.Errorf("invalid step in %q", spec)
		}
		if lo < min || hi > max || lo > hi {
			return nil, fmt.Errorf("out of range (%d-%d) in %q", min, max, spec)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	return out, nil
}

func parse(expr string) (*parsed, error) {
	f := strings.Fields(expr)
	if len(f) != 5 && len(f) != 6 {
		return nil, errors.New("cron must have 5 or 6 fields: [second] minute hour day month weekday")
	}
	off := len(f) - 5
	var c parsed
	var err error
	if off == 1 {
		if c.second, err = parseField(f[0], 0, 59); err != nil {
			return nil, err
		}
	} else {
		c.second = map[int]bool{0: true}
	}
	// TS parses dow first (its error wins when several fields are bad), then minute … month.
	if c.dow, err = parseField(f[4+off], 0, 7); err != nil {
		return nil, err
	}
	if c.dow[7] {
		delete(c.dow, 7)
		c.dow[0] = true
	}
	if c.minute, err = parseField(f[off], 0, 59); err != nil {
		return nil, err
	}
	if c.hour, err = parseField(f[1+off], 0, 23); err != nil {
		return nil, err
	}
	if c.dom, err = parseField(f[2+off], 1, 31); err != nil {
		return nil, err
	}
	if c.month, err = parseField(f[3+off], 1, 12); err != nil {
		return nil, err
	}
	c.domStar = f[2+off] == "*"
	c.dowStar = f[4+off] == "*"
	return &c, nil
}

func (c *parsed) clockMatches(t time.Time) bool {
	if !c.minute[t.Minute()] || !c.hour[t.Hour()] || !c.month[int(t.Month())] {
		return false
	}
	domOK, dowOK := c.dom[t.Day()], c.dow[int(t.Weekday())]
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dowOK
	case c.dowStar:
		return domOK
	}
	return domOK || dowOK
}

var cache sync.Map // expr → *parsed

func getParsed(expr string) (*parsed, error) {
	if c, ok := cache.Load(expr); ok {
		return c.(*parsed), nil
	}
	c, err := parse(expr)
	if err != nil {
		return nil, err
	}
	cache.Store(expr, c)
	return c, nil
}

// maxCatchup: a sub-minute fire missed during a long downtime is never replayed.
const maxCatchup = 90

// Due is cronDue: did a scheduled second occur in (max(last+1, now-90), now]? last nil = never run.
// Jitter-proof (a late tick still fires) and deduped on the last start. Errors on a bad expression.
func Due(expr string, last *int64, now int64) (bool, error) {
	c, err := getParsed(expr)
	if err != nil {
		return false, err
	}
	lo := now - maxCatchup
	if last != nil && *last+1 > lo {
		lo = *last + 1
	}
	for t := lo; t <= now; t++ {
		if !c.second[int(((t%60)+60)%60)] {
			continue
		}
		if c.clockMatches(time.Unix(t, 0)) {
			return true, nil
		}
	}
	return false, nil
}

// FiresSubMinute is firesSubMinute: a seconds field with more than one value.
func FiresSubMinute(expr string) (bool, error) {
	c, err := getParsed(expr)
	if err != nil {
		return false, err
	}
	return len(c.second) > 1, nil
}

// Validate is validateCron: "" when valid, else the parser's reason.
func Validate(expr string) string {
	if _, err := parse(expr); err != nil {
		return err.Error()
	}
	return ""
}

// NextRuns is nextRuns: the next count fire times strictly after from (a ~1-year minute scan).
func NextRuns(expr string, count int, from time.Time) ([]time.Time, error) {
	c, err := parse(expr)
	if err != nil {
		return nil, err
	}
	secs := make([]int, 0, len(c.second))
	for s := range c.second {
		secs = append(secs, s)
	}
	sort.Ints(secs)
	var out []time.Time
	d := from.Truncate(time.Second)
	d = time.Date(d.Year(), d.Month(), d.Day(), d.Hour(), d.Minute(), 0, 0, d.Location())
	for i := 0; i < 366*24*60 && len(out) < count; i++ {
		if c.clockMatches(d) {
			for _, s := range secs {
				if len(out) >= count {
					break
				}
				if t := d.Add(time.Duration(s) * time.Second); t.After(from) {
					out = append(out, t)
				}
			}
		}
		d = d.Add(time.Minute)
	}
	return out, nil
}
