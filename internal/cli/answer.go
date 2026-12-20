package cli

import (
	"math"
	"regexp"
	"strings"
	"time"
)

var (
	pickTokenRe = regexp.MustCompile(`^\d+(?:,\d+)*$`)
	textForQRe  = regexp.MustCompile(`^(\d+)=([\s\S]*)$`)
)

// The selector, verified against the live Claude TUI: the questions are a tab bar ending in a
// Submit tab.
//   - single-select, normal option: its digit selects it AND advances to the next tab;
//   - single-select, "Other": its digit focuses the write-in row; type, then Enter commits + advances;
//   - multi-select: each digit toggles in place (the cursor stays on the first row); for "Other",
//     arrow down to the write-in row, type, arrow back up; then Tab advances;
//   - after the last question focus is on Submit: Enter submits.
//
// OpenCode's question dialog (its 1.19 TUI) takes the same keys but one: its write-in row is edited only
// once focused by its digit (typing on it unfocused drives the dialog — j/k/h/l are its arrows), and
// Enter commits the text, multi-select too.
const (
	keyStep = 150 * time.Millisecond // between keystrokes
	keyBeat = 280 * time.Millisecond // a focused text field's time before/after typing
	keyDown = "\x1b[B"
	keyUp   = "\x1b[A"
)

// sendKeys writes raw keystroke bytes into a run's live PTY, as the board's terminal does.
func (c *cli) sendKeys(runID, data string) {
	c.api("POST", "/api/runs/"+runID+"/feedback", obj("data", data))
}

// cmdTaskAnswer answers a pending AskUserQuestion: one token per question (positional or --pick),
// each a comma-list of option numbers; the "Other" write-in is the slot after the real options,
// its text from --text "[Q=]…".
func (c *cli) cmdTaskAnswer(id string, rest []string) {
	if id == "" {
		c.fail(`usage: stackboard task answer <id> [N…] [--pick N] [--text "[Q=]…"]`)
	}
	runID := c.latestRunID(id)
	rid := jsStr(runID)

	question := get(c.api("GET", "/api/v2/runs/"+rid+"/question", nil), "question")
	questions := items(get(question, "questions"))
	if !truthy(question) || len(questions) == 0 {
		if c.jsonOut {
			c.printJSON(obj("question", nil))
			return
		}
		c.log(c.dim("no pending question for task #" + id + " (run #" + rid + ")"))
		return
	}
	// v2 drops `running` from the question route as derivable: a run is live while a PTY is bound.
	session := getU(c.api("GET", "/api/v2/runs/"+rid, nil), "session")
	running := session != nil

	multiQuestion := len(questions) > 1
	freeSlot := func(qi int) int { return len(items(get(questions[qi], "options"))) + 1 }
	multi := func(qi int) bool { return truthy(get(questions[qi], "multiSelect")) }
	example := func() string {
		var parts []string
		for i := range questions {
			if multi(i) {
				parts = append(parts, itoa(i+1)+",…")
			} else {
				parts = append(parts, itoa(i+1))
			}
		}
		return strings.Join(parts, " ")
	}

	var tokens []string
	if p, ok := c.flags["pick"]; ok {
		tokens = []string{jsStr(p)}
	} else {
		for _, t := range rest {
			if pickTokenRe.MatchString(t) {
				tokens = append(tokens, t)
			}
		}
	}
	var picks [][]float64
	for _, t := range tokens {
		var nums []float64
		for _, s := range strings.Split(t, ",") {
			nums = append(nums, jsNumber(s))
		}
		picks = append(picks, nums)
	}
	hasPick := len(picks) > 0

	var textVals []string
	switch t := c.flags["text"].(type) {
	case []string:
		textVals = t
	case nil:
	default:
		textVals = []string{jsStr(t)}
	}
	texts := map[int]string{}
	var textOrder []int
	setText := func(q int, s string) {
		if _, ok := texts[q]; !ok {
			textOrder = append(textOrder, q)
		}
		texts[q] = s
	}
	for _, t := range textVals {
		if m := textForQRe.FindStringSubmatch(t); m != nil {
			setText(int(jsNumber(m[1])), m[2])
		} else if multiQuestion {
			c.fail(`--text needs a question prefix on a multi-question form, e.g. --text "2=your answer"`)
		} else {
			setText(1, t)
		}
	}
	hasText := len(texts) > 0

	// Every question, always — so the user sees what they are answering.
	if c.jsonOut {
		c.printJSON(obj("runId", runID, "running", running, "question", question))
	} else {
		for qi, qq := range questions {
			tag := ""
			if multiQuestion {
				tag = "Q" + itoa(qi+1) + " · "
			}
			c.log(c.bold(or(get(qq, "header"), "Question")) + "  " + c.dim(tag+"task #"+id+" · run #"+rid))
			c.log(jsStr(getU(qq, "question")))
			opts := items(get(qq, "options"))
			for i, o := range opts {
				desc := ""
				if d := get(o, "description"); truthy(d) {
					desc = c.dim(" — " + jsStr(d))
				}
				c.log("  " + c.cyan(itoa(i+1)) + ". " + c.bold(getU(o, "label")) + desc)
			}
			hint := `Other — free text via --text "…"`
			if multiQuestion {
				hint = `Other — free text via --text "` + itoa(qi+1) + `=…"`
			}
			c.log("  " + c.cyan(itoa(len(opts)+1)) + ". " + c.dim(hint))
			if multi(qi) {
				c.log(c.yellow("  (multi-select — pick one or more, e.g. 1,3)"))
			}
			if multiQuestion {
				c.log("")
			}
		}
	}

	if !running {
		if !c.jsonOut {
			c.log(c.dim("\nsession isn't live — resume it from the board, then answer."))
		}
		c.exitWith(1)
	}

	// No selection yet → informational: the form and how to answer it.
	if !hasPick && !hasText {
		if !c.jsonOut {
			f := itoa(freeSlot(0))
			switch {
			case multiQuestion:
				c.log(c.dim("\nanswer with: stackboard task answer " + id + " " + example() + `   (one token per question; ` + f + `=Other → --text "1=…")`))
			case multi(0):
				c.log(c.dim("\nanswer with: stackboard task answer " + id + ` <N[,N…]>   (multi-select; ` + f + ` = Other → add --text "…")`))
			default:
				c.log(c.dim("\nanswer with: stackboard task answer " + id + ` <N>   (or ` + f + ` for Other with --text "…")`))
			}
		}
		return
	}

	// --text alone on a single single-select form is shorthand for "pick Other".
	if !hasPick && hasText {
		if multiQuestion {
			c.fail("multi-question form — pass one pick token per question (e.g. `" + id + " " + example() + "`)")
		}
		if multi(0) {
			c.fail("multi-select question — pass the option numbers, including " + itoa(freeSlot(0)) + " for Other (e.g. `" + id + " " + itoa(freeSlot(0)) + "`)")
		}
		picks = append(picks, []float64{float64(freeSlot(0))})
	}

	if len(picks) != len(questions) {
		if multiQuestion {
			c.fail("this call has " + itoa(len(questions)) + " questions — pass one token each (e.g. `" + id + " " + example() + "`)")
		}
		if multi(0) {
			c.fail("pass one or more comma-separated option numbers")
		}
		c.fail("pass a single option number")
	}
	for qi, nums := range picks {
		F := float64(freeSlot(qi))
		where := ""
		if multiQuestion {
			where = "Q" + itoa(qi+1) + ": "
		}
		if len(nums) == 0 {
			c.fail(where + "needs at least one option")
		}
		if !multi(qi) && len(nums) > 1 {
			c.fail(where + "single-select — pass exactly one number")
		}
		wantsOther := false
		for _, n := range nums {
			if n != math.Trunc(n) || math.IsNaN(n) || n < 1 || n > F {
				c.fail(where + "pick must be 1–" + jsNumberString(F) + " (" + jsNumberString(F) + " = Other / free text)")
			}
			wantsOther = wantsOther || n == F
		}
		_, hasT := texts[qi+1]
		if wantsOther && !hasT {
			c.fail(where + "option " + jsNumberString(F) + ` is "Other" — supply its text with --text "` + itoa(qi+1) + `=your answer"`)
		}
		if !wantsOther && hasT {
			c.fail(where + `--text "` + itoa(qi+1) + `=…" was given but option ` + jsNumberString(F) + " (Other) isn't among the picks")
		}
	}
	for _, k := range textOrder {
		if k < 1 || k > len(questions) {
			are := "are " + itoa(len(questions)) + " questions"
			if len(questions) == 1 {
				are = "is 1 question"
			}
			c.fail(`--text "` + itoa(k) + `=…" targets question ` + itoa(k) + ", but there " + are)
		}
	}

	key := func(data string, wait time.Duration) {
		c.sendKeys(rid, data)
		sleep(wait)
	}
	for qi, nums := range picks {
		F := float64(freeSlot(qi))
		txt := texts[qi+1]
		if !multi(qi) {
			if nums[0] == F {
				key(jsNumberString(F), keyBeat) // focus the write-in row
				key(txt, keyBeat)               // type the free text
				key("\r", keyStep)              // commit + auto-advance
			} else {
				key(jsNumberString(nums[0]), keyStep) // select + auto-advance
			}
			continue
		}
		other := false
		for _, n := range nums {
			if n == F {
				other = true
				continue // the write-in is reached by arrow navigation below
			}
			key(jsNumberString(n), keyStep) // toggle in place
		}
		if other && launcherHarness(c.api("GET", "/api/v2/settings", nil), get(session, "launcher")) == "opencode" {
			key(jsNumberString(F), keyBeat) // focus the write-in row
			key(txt, keyBeat)
			key("\r", keyStep) // commit it, checked
		} else if other {
			for d := 0; d < int(F)-1; d++ {
				key(keyDown, keyStep)
			}
			key(txt, keyBeat) // typing auto-checks the row
			for d := 0; d < int(F)-1; d++ {
				key(keyUp, keyStep)
			}
		}
		key("\t", keyStep) // advance to the next tab
	}
	c.sendKeys(rid, "\r") // Submit tab → submit

	labels := make([]string, len(picks))
	for qi, nums := range picks {
		F := float64(freeSlot(qi))
		var parts []string
		for _, n := range nums {
			if n == F {
				parts = append(parts, "“"+texts[qi+1]+"”")
			} else {
				parts = append(parts, jsStr(getU(items(get(questions[qi], "options"))[int(n)-1], "label")))
			}
		}
		labels[qi] = strings.Join(parts, " + ")
	}
	if c.jsonOut {
		pk := make([]any, len(picks))
		for i, nums := range picks {
			row := make([]any, len(nums))
			for j, n := range nums {
				row[j] = n
			}
			pk[i] = row
		}
		ls := make([]any, len(labels))
		for i, l := range labels {
			ls[i] = l
		}
		c.log(stringify(obj("ok", true, "picks", pk, "labels", ls), false))
		return
	}
	if multiQuestion {
		var parts []string
		for i, l := range labels {
			parts = append(parts, "Q"+itoa(i+1)+"="+c.bold(l))
		}
		c.log(c.green("answered task #" + id + ": " + strings.Join(parts, ", ")))
		return
	}
	c.log(c.green("answered task #" + id + ": " + c.bold(labels[0])))
}
