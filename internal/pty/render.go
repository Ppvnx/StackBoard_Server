package pty

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"golang.org/x/text/width"
)

// RenderText replays a raw PTY buffer through a small terminal emulator and returns the final screen
// as text (lib/render_buffer.ts, ?format=text): a VT stream is cursor moves and in-place redraws, so
// stripping escapes would stack every frame. cols/rows must be the PTY's. A composer line whose text
// is ALL dim (Claude's ghost autosuggestion — recalled, never typed) is labelled as such.
//
// ponytail: the subset of xterm a TUI's output exercises — cursor movement, erase/insert/delete,
// scroll regions, the alternate screen, SGR dim, OSC/DCS skipped. Not a conformance-grade emulator;
// swap in one (charmbracelet/x/vt) if a consumer needs more.
func RenderText(data string, cols, rows int) string {
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 1000
	}
	t := newVT(max(20, cols), max(1, rows))
	t.write(data)
	buf := t.main
	if t.alt != nil {
		buf = t.alt
	}
	lines := make([]string, len(buf))
	for i, l := range buf {
		if g, ok := ghostSuggestion(l); ok {
			lines[i] = g
		} else {
			lines[i] = l.text()
		}
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

const scrollback = 10000

type cell struct {
	r    rune // 0 = never written (a null cell); -1 = the right half of a wide char
	dim  bool
	wide bool
}

type vline []cell

// text is translateToString(trimRight): null cells read as spaces, trailing ones trimmed.
func (l vline) text() string {
	end := len(l)
	for end > 0 && l[end-1].r == 0 {
		end--
	}
	var b strings.Builder
	for _, c := range l[:end] {
		switch c.r {
		case 0:
			b.WriteByte(' ')
		case -1:
		default:
			b.WriteRune(c.r)
		}
	}
	return b.String()
}

const prompt = '❯'

// ghostSuggestion: `❯` (after any null cells) followed by text whose every inked cell is dim.
func ghostSuggestion(l vline) (string, bool) {
	x := 0
	for x < len(l) && l[x].r == 0 {
		x++
	}
	if x >= len(l) || l[x].r != prompt {
		return "", false
	}
	var text strings.Builder
	allDim := true
	for _, c := range l[x+1:] {
		if c.r <= 0 {
			continue
		}
		text.WriteRune(c.r)
		if strings.TrimSpace(string(c.r)) != "" && !c.dim {
			allDim = false
		}
	}
	t := strings.TrimSpace(text.String())
	if !allDim || t == "" {
		return "", false
	}
	var q bytes.Buffer
	enc := json.NewEncoder(&q)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(t)
	return string(prompt) + " (ghost autosuggestion — recalled text, NOT typed by the user: " + strings.TrimSpace(q.String()) + ")", true
}

type vt struct {
	cols, rows  int
	main        []vline // scrollback + the screen (its last rows lines)
	alt         []vline // the alternate screen, while active
	x, y        int     // cursor on the screen
	wrapPending bool
	dim         bool
	saved       [2]int
	top, bottom int // scroll region, screen rows
}

func newVT(cols, rows int) *vt {
	t := &vt{cols: cols, rows: rows, top: 0, bottom: rows - 1}
	for i := 0; i < rows; i++ {
		t.main = append(t.main, make(vline, cols))
	}
	return t
}

func (t *vt) screen() []vline {
	if t.alt != nil {
		return t.alt
	}
	return t.main[len(t.main)-t.rows:]
}

func (t *vt) line(y int) vline { return t.screen()[y] }

func (t *vt) clamp() {
	t.x = min(max(t.x, 0), t.cols-1)
	t.y = min(max(t.y, 0), t.rows-1)
	t.wrapPending = false
}

// scrollUp moves the region up n lines; a full-screen scroll of the main buffer feeds scrollback.
func (t *vt) scrollUp(n int) {
	for ; n > 0; n-- {
		if t.alt == nil && t.top == 0 && t.bottom == t.rows-1 {
			t.main = append(t.main, make(vline, t.cols))
			if over := len(t.main) - t.rows - scrollback; over > 0 {
				t.main = t.main[over:]
			}
			continue
		}
		s := t.screen()
		copy(s[t.top:t.bottom], s[t.top+1:t.bottom+1])
		s[t.bottom] = make(vline, t.cols)
	}
}

func (t *vt) scrollDown(n int) {
	s := t.screen()
	for ; n > 0; n-- {
		copy(s[t.top+1:t.bottom+1], s[t.top:t.bottom])
		s[t.top] = make(vline, t.cols)
	}
}

func (t *vt) lineFeed() {
	t.wrapPending = false
	if t.y == t.bottom {
		t.scrollUp(1)
	} else if t.y < t.rows-1 {
		t.y++
	}
}

func (t *vt) put(r rune) {
	w := 1
	if k := width.LookupRune(r).Kind(); k == width.EastAsianWide || k == width.EastAsianFullwidth {
		w = 2
	}
	if t.wrapPending || t.x+w > t.cols {
		t.x = 0
		t.lineFeed()
	}
	l := t.line(t.y)
	l[t.x] = cell{r: r, dim: t.dim, wide: w == 2}
	if w == 2 && t.x+1 < t.cols {
		l[t.x+1] = cell{r: -1}
	}
	if t.x+w >= t.cols {
		t.x = t.cols - 1
		t.wrapPending = true
	} else {
		t.x += w
	}
}

func (t *vt) erase(l vline, from, to int) {
	for i := max(from, 0); i < min(to, len(l)); i++ {
		l[i] = cell{}
	}
}

func (t *vt) write(s string) {
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == 0x1b:
			i = t.escape(rs, i+1)
		case r == '\r':
			t.x, t.wrapPending = 0, false
		case r == '\n' || r == '\v' || r == '\f':
			t.lineFeed()
		case r == '\b':
			if t.x > 0 {
				t.x--
			}
			t.wrapPending = false
		case r == '\t':
			t.x = min((t.x/8+1)*8, t.cols-1)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
		default:
			t.put(r)
		}
	}
}

// escape handles the sequence after ESC at rs[i]; returns the index of its last rune.
func (t *vt) escape(rs []rune, i int) int {
	if i >= len(rs) {
		return i
	}
	switch rs[i] {
	case '[':
		return t.csi(rs, i+1)
	case ']', 'P', '_', '^', 'X': // OSC / DCS / APC / PM / SOS: skip to BEL or ST
		for j := i + 1; j < len(rs); j++ {
			if rs[j] == 0x07 {
				return j
			}
			if rs[j] == 0x1b && j+1 < len(rs) && rs[j+1] == '\\' {
				return j + 1
			}
		}
		return len(rs)
	case '(', ')', '*', '+', '#', '%':
		return i + 1
	case '7':
		t.saved = [2]int{t.x, t.y}
	case '8':
		t.x, t.y = t.saved[0], t.saved[1]
		t.clamp()
	case 'M': // reverse index
		if t.y == t.top {
			t.scrollDown(1)
		} else if t.y > 0 {
			t.y--
		}
	case 'D':
		t.lineFeed()
	case 'E':
		t.x = 0
		t.lineFeed()
	case 'c':
		*t = *newVT(t.cols, t.rows)
	}
	return i
}

func (t *vt) csi(rs []rune, i int) int {
	start := i
	for i < len(rs) && rs[i] >= 0x30 && rs[i] <= 0x3f { // params
		i++
	}
	params := string(rs[start:i])
	for i < len(rs) && rs[i] >= 0x20 && rs[i] <= 0x2f { // intermediates
		i++
	}
	if i >= len(rs) {
		return i
	}
	final := rs[i]
	private := strings.HasPrefix(params, "?")
	if private || strings.HasPrefix(params, ">") || strings.HasPrefix(params, "=") {
		params = params[1:]
	}
	var ps []int
	for _, p := range strings.Split(params, ";") {
		if j := strings.IndexByte(p, ':'); j >= 0 {
			p = p[:j]
		}
		n, _ := strconv.Atoi(p)
		ps = append(ps, n)
	}
	arg := func(k, def int) int {
		if k < len(ps) && ps[k] != 0 {
			return ps[k]
		}
		return def
	}
	switch final {
	case 'A':
		t.y = max(t.y-arg(0, 1), 0)
		t.wrapPending = false
	case 'B', 'e':
		t.y = min(t.y+arg(0, 1), t.rows-1)
		t.wrapPending = false
	case 'C', 'a':
		t.x = min(t.x+arg(0, 1), t.cols-1)
		t.wrapPending = false
	case 'D':
		t.x = max(t.x-arg(0, 1), 0)
		t.wrapPending = false
	case 'E':
		t.y, t.x = min(t.y+arg(0, 1), t.rows-1), 0
		t.wrapPending = false
	case 'F':
		t.y, t.x = max(t.y-arg(0, 1), 0), 0
		t.wrapPending = false
	case 'G', '`':
		t.x = arg(0, 1) - 1
		t.clamp()
	case 'H', 'f':
		t.y, t.x = arg(0, 1)-1, arg(1, 1)-1
		t.clamp()
	case 'd':
		t.y = arg(0, 1) - 1
		t.clamp()
	case 'J':
		s := t.screen()
		switch arg(0, 0) {
		case 0:
			t.erase(s[t.y], t.x, t.cols)
			for y := t.y + 1; y < t.rows; y++ {
				t.erase(s[y], 0, t.cols)
			}
		case 1:
			for y := 0; y < t.y; y++ {
				t.erase(s[y], 0, t.cols)
			}
			t.erase(s[t.y], 0, t.x+1)
		case 2:
			for y := 0; y < t.rows; y++ {
				t.erase(s[y], 0, t.cols)
			}
		case 3:
			if t.alt == nil {
				t.main = t.main[len(t.main)-t.rows:]
			}
		}
	case 'K':
		l := t.line(t.y)
		switch arg(0, 0) {
		case 0:
			t.erase(l, t.x, t.cols)
		case 1:
			t.erase(l, 0, t.x+1)
		case 2:
			t.erase(l, 0, t.cols)
		}
	case 'X':
		t.erase(t.line(t.y), t.x, t.x+arg(0, 1))
	case 'P':
		l, n := t.line(t.y), min(arg(0, 1), t.cols-t.x)
		copy(l[t.x:], l[t.x+n:])
		t.erase(l, t.cols-n, t.cols)
	case '@':
		l, n := t.line(t.y), min(arg(0, 1), t.cols-t.x)
		copy(l[t.x+n:], l[t.x:t.cols-n])
		t.erase(l, t.x, t.x+n)
	case 'L', 'M':
		if t.y < t.top || t.y > t.bottom {
			break
		}
		top := t.top
		t.top = t.y
		if final == 'L' {
			t.scrollDown(arg(0, 1))
		} else {
			s := t.screen()
			for n := arg(0, 1); n > 0; n-- {
				copy(s[t.top:t.bottom], s[t.top+1:t.bottom+1])
				s[t.bottom] = make(vline, t.cols)
			}
		}
		t.top = top
	case 'S':
		t.scrollUp(arg(0, 1))
	case 'T':
		t.scrollDown(arg(0, 1))
	case 'r':
		if !private {
			t.top, t.bottom = arg(0, 1)-1, arg(1, t.rows)-1
			if t.top < 0 || t.bottom >= t.rows || t.top >= t.bottom {
				t.top, t.bottom = 0, t.rows-1
			}
			t.x, t.y, t.wrapPending = 0, 0, false
		}
	case 's':
		t.saved = [2]int{t.x, t.y}
	case 'u':
		t.x, t.y = t.saved[0], t.saved[1]
		t.clamp()
	case 'm':
		if len(ps) == 0 {
			ps = []int{0}
		}
		for _, p := range ps {
			switch p {
			case 0, 22:
				t.dim = false
			case 2:
				t.dim = true
			}
		}
	case 'h', 'l':
		if !private {
			break
		}
		for _, p := range ps {
			switch p {
			case 1049, 1047, 47:
				if final == 'h' && t.alt == nil {
					if p == 1049 {
						t.saved = [2]int{t.x, t.y}
					}
					for i := 0; i < t.rows; i++ {
						t.alt = append(t.alt, make(vline, t.cols))
					}
				} else if final == 'l' && t.alt != nil {
					t.alt = nil
					if p == 1049 {
						t.x, t.y = t.saved[0], t.saved[1]
					}
				}
				t.top, t.bottom = 0, t.rows-1
				t.clamp()
			}
		}
	}
	return i
}
