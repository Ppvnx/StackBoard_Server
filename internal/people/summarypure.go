package people

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Tiers: a call about one person alone, or the ONE call everybody else shares.
const (
	TierIndividual = "individual"
	TierGroup      = "group"
)

// Budget is how much one call may carry per person (BUDGET); PerKind is per SOURCE, so a week of
// meetings cannot crowd a person's tickets out.
type Budget struct{ PerKind, Clip, MeetingClip, MaxItems int }

// Budgets is BUDGET.
var Budgets = map[string]Budget{
	TierIndividual: {PerKind: 10, Clip: 500, MeetingClip: 1200, MaxItems: 5},
	TierGroup:      {PerKind: 2, Clip: 160, MeetingClip: 240, MaxItems: 2},
}

var refPrefix = map[string]string{"ticket": "J", "pr": "G", "slack": "S", "meeting": "M", "email": "E"}

// Activity is one local record a summary may be written from (ActivityItem); At is epoch ms.
type Activity struct {
	Kind  string  `json:"kind"`
	Where string  `json:"where"`
	Who   *string `json:"who"`
	Text  string  `json:"text"`
	Link  *string `json:"link"`
	At    *int64  `json:"at"`
	Ref   string  `json:"-"` // handed out by BudgetItems
}

// TierConfig is settings.people: the user's two lists of person ids.
type TierConfig struct {
	Individual []string `json:"individual"`
	Grouped    []string `json:"grouped"`
}

// PickTier is pickTier: the sprint is the default one-at-a-time list; `grouped` wins, so taking a
// sprint-mate OUT is possible at all.
func PickTier(id string, inSprint bool, cfg TierConfig) string {
	if slices.Contains(cfg.Grouped, id) {
		return TierGroup
	}
	if slices.Contains(cfg.Individual, id) || inSprint {
		return TierIndividual
	}
	return TierGroup
}

var wsRun = regexp.MustCompile(`[\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]+`)

// clipTo collapses whitespace, trims, and clips to n UTF-16 units with an ellipsis.
func clipTo(text string, n int) string {
	s := strings.TrimFunc(wsRun.ReplaceAllString(text, " "), jsSpace)
	u := utf16.Encode([]rune(s))
	if len(u) <= n {
		return s
	}
	return string(utf16.Decode(u[:n-1])) + "…"
}

func at0(a Activity) int64 {
	if a.At == nil {
		return 0
	}
	return *a.At
}

// BudgetItems is budgetItems: newest first within each source, capped per source, each text clipped,
// and every survivor handed its reference (J1, S2, …).
func BudgetItems(items []Activity, tier string) []Activity {
	b := Budgets[tier]
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(x, y Activity) int {
		switch ax, ay := at0(x), at0(y); {
		case ay > ax:
			return 1
		case ay < ax:
			return -1
		}
		return 0
	})
	count := map[string]int{}
	out := []Activity{}
	for _, it := range sorted {
		count[it.Kind]++
		n := count[it.Kind]
		if n > b.PerKind {
			continue
		}
		clip := b.Clip
		if it.Kind == "meeting" {
			clip = b.MeetingClip
		}
		it.Text = clipTo(it.Text, clip)
		prefix := refPrefix[it.Kind]
		if prefix == "" {
			prefix = "X"
		}
		it.Ref = prefix + strconv.Itoa(n)
		out = append(out, it)
	}
	return out
}

// HashItems is hashItems: what a person's input hashes to — CONTENT only, so a moved timestamp on an
// unchanged record is not a reason to ask again.
func HashItems(items []Activity) string {
	h := sha1.New()
	for _, it := range items {
		h.Write([]byte(it.Kind + "\x00" + it.Where + "\x00" + it.Text + "\x01"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Asked is one person in a summary call: their tag (P1…), name and budgeted records.
type Asked struct {
	Tag, Name string
	Items     []Activity
}

func day(at *int64) string {
	if at == nil || *at == 0 {
		return "undated"
	}
	return time.UnixMilli(*at).UTC().Format("2006-01-02")
}

// RenderPeople is renderPeople: one block per person, one line per record led by its reference.
func RenderPeople(people []Asked) string {
	blocks := make([]string, len(people))
	for i, p := range people {
		lines := make([]string, len(p.Items))
		for j, it := range p.Items {
			lines[j] = "[" + it.Ref + "] " + it.Kind + " · " + it.Where + " · " + day(it.At) + " · " + it.Text
		}
		blocks[i] = "## " + p.Tag + " — " + p.Name + "\n" + strings.Join(lines, "\n")
	}
	return strings.Join(blocks, "\n\n")
}

// SummaryItem is one item of a parsed answer: what it says and the references it cites.
type SummaryItem struct {
	Title   string   `json:"title"`
	Summary string   `json:"summary"`
	Refs    []string `json:"refs"`
}

// Summary is one person's parsed answer.
type Summary struct {
	Headline string        `json:"headline"`
	Items    []SummaryItem `json:"items"`
}

var trailingComma = regexp.MustCompile(`,[\t\n\v\f\r \x{a0}\x{feff}]*$`)

// ParseSummaries is parseSummaries — the rule that makes a generated summary safe to show. One JSON
// object per line (a cut-off answer loses its last line and nothing else); only people who were
// asked about; only items citing a reference THAT person was handed (unknown refs dropped, then
// ref-less items, then item-less people). A later line for the same person replaces an earlier one.
func ParseSummaries(text string, people []Asked, maxItems int) (map[string]Summary, []string) {
	refsOf := map[string]map[string]bool{}
	for _, p := range people {
		set := map[string]bool{}
		for _, it := range p.Items {
			set[it.Ref] = true
		}
		refsOf[p.Tag] = set
	}
	out := map[string]Summary{}
	var order []string
	for _, line := range strings.Split(text, "\n") {
		at := strings.Index(line, "{")
		if at < 0 {
			continue
		}
		var row struct {
			P        any             `json:"p"`
			Headline any             `json:"headline"`
			Items    json.RawMessage `json:"items"`
		}
		if json.Unmarshal([]byte(trailingComma.ReplaceAllString(line[at:], "")), &row) != nil {
			continue
		}
		tag, _ := row.P.(string)
		known, ok := refsOf[tag]
		headline, isStr := row.Headline.(string)
		var rawItems []json.RawMessage
		if !ok || !isStr || json.Unmarshal(row.Items, &rawItems) != nil || rawItems == nil {
			continue
		}
		items := []SummaryItem{}
		for _, raw := range rawItems {
			if len(items) >= maxItems {
				break
			}
			var it struct {
				Title   any `json:"title"`
				Summary any `json:"summary"`
				Refs    any `json:"refs"`
			}
			_ = json.Unmarshal(raw, &it)
			title, ok := it.Title.(string)
			if !ok || strings.TrimFunc(title, jsSpace) == "" {
				continue
			}
			var refs []string
			if arr, ok := it.Refs.([]any); ok {
				for _, r := range arr {
					if s, ok := r.(string); ok && known[s] && !slices.Contains(refs, s) {
						refs = append(refs, s)
					}
				}
			}
			if len(refs) == 0 {
				continue
			}
			items = append(items, SummaryItem{clipTo(title, 90), clipTo(jsString(it.Summary), 320), refs})
		}
		if len(items) == 0 || strings.TrimFunc(headline, jsSpace) == "" {
			continue
		}
		if _, seen := out[tag]; !seen {
			order = append(order, tag)
		}
		out[tag] = Summary{clipTo(headline, 220), items}
	}
	return out, order
}

// jsString is String(v ?? "") for a JSON value.
func jsString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}
