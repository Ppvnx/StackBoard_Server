// Package daemon is the PTY plumbing every terminal surface shares: the detached PTY daemon
// (`stackboard pty-daemon`, the port of scripts/pty-daemon.mjs) and its client (lib/pty_daemon.ts),
// the in-process PTY the unmanaged families spawn, and the rolling replay buffer
// (lib/terminal_buffer.ts) with its offset arithmetic.
//
// Offsets are counted in UTF-16 code units — JS string length — because that is what the
// TypeScript daemon minted and what every client splices on. Go strings are UTF-8, so every length,
// slice and offset here goes through Len16 / Tail16 / Drop16.
package daemon

import (
	"strings"
	"unicode/utf8"
)

// MaxReplay is the rolling history per session, in UTF-16 units (lib/terminal_buffer.ts MAX_REPLAY).
const MaxReplay = 256 * 1024

// Replay is a session's rolling output buffer plus its all-time length. The trim is amortised: the
// buffer may grow to 2x MaxReplay before it is cut back to MaxReplay, and Read never returns more
// than MaxReplay — a full-screen TUI pins the buffer at the cap, and cutting on every chunk would
// copy the whole buffer per chunk.
type Replay struct {
	buf   string
	units int   // Len16(buf)
	Total int64 // all-time units ever appended — the stream offset just past buf's end
}

// Append adds a chunk and returns its all-time start offset (Total before the append).
func (r *Replay) Append(data string) int64 {
	off := r.Total
	n := Len16(data)
	r.Total += int64(n)
	r.buf += data
	r.units += n
	if r.units > MaxReplay*2 {
		r.buf = Tail16(r.buf, MaxReplay)
		r.units = Len16(r.buf)
	}
	return off
}

// Read is the buffer sliced to its last MaxReplay units.
func (r *Replay) Read() string {
	if r.units > MaxReplay {
		return Tail16(r.buf, MaxReplay)
	}
	return r.buf
}

// Seed replaces the buffer and total (a re-attach seeding from the daemon's own replay).
func (r *Replay) Seed(data string, total int64) {
	r.buf, r.units, r.Total = data, Len16(data), total
}

// Last is the last n units of the raw buffer (a scan window; may exceed what Read returns).
func (r *Replay) Last(n int) string {
	if n >= r.units {
		return r.buf
	}
	return Tail16(r.buf, n)
}

// Len16 is the length of s in UTF-16 code units (JS string length).
func Len16(s string) int {
	n := 0
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c < 0x80:
			i++
		case c >= 0xF0: // 4-byte UTF-8 = a supplementary rune = a surrogate pair
			n++
			i += 4
		case c >= 0xE0:
			i += 3
		default:
			i += 2
		}
		n++
	}
	return n
}

// Tail16 is the suffix of s holding its last n UTF-16 units (all of s when shorter). Where the cut
// falls inside a surrogate pair, JS would keep a lone low surrogate; that one unit becomes U+FFFD,
// so the length — and every offset computed from it — is unchanged.
func Tail16(s string, n int) string {
	units := 0
	i := len(s)
	for i > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:i])
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			if units+1 == n { // half a pair fits
				return "�" + s[i:]
			}
			return s[i:]
		}
		units += w
		i -= size
	}
	return s
}

// Drop16 is s without its first k UTF-16 units (JS s.slice(k)). A cut inside a surrogate pair keeps
// the low half as U+FFFD, the same one unit JS keeps.
func Drop16(s string, k int) string {
	if k <= 0 {
		return s
	}
	units := 0
	for i, r := range s {
		if units == k {
			return s[i:]
		}
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > k { // k lands between the two halves
			return "�" + s[i+utf8.RuneLen(r):]
		}
		units += w
	}
	return ""
}

// Head16 is the prefix of s holding its first n UTF-16 units (JS s.slice(0, n)); a half pair at the
// end becomes U+FFFD.
func Head16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			if units < n {
				return s[:i] + "�"
			}
			return s[:i]
		}
		units += w
	}
	return s
}

// Decoder turns PTY bytes into strings the way node-pty's StringDecoder does: a multi-byte sequence
// split across reads is carried to the next one, and an invalid byte sequence becomes U+FFFD (one
// per maximal ill-formed subpart, the WHATWG rule Node follows).
type Decoder struct{ carry []byte }

// Decode returns the text of p, holding back an incomplete trailing sequence.
func (d *Decoder) Decode(p []byte) string {
	if len(d.carry) > 0 {
		p = append(d.carry, p...)
		d.carry = nil
	}
	// Hold back an incomplete (but so far valid) trailing sequence.
	if k := incompleteTail(p); k > 0 {
		d.carry = append([]byte(nil), p[len(p)-k:]...)
		p = p[:len(p)-k]
	}
	if utf8.Valid(p) {
		return string(p)
	}
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); {
		r, size := utf8.DecodeRune(p[i:])
		if r != utf8.RuneError || size > 1 {
			b.WriteString(string(p[i : i+size]))
			i += size
			continue
		}
		b.WriteRune(utf8.RuneError)
		i += maximalSubpart(p[i:])
	}
	return b.String()
}

// Flush returns whatever partial sequence is still carried, as U+FFFD (the stream ended).
func (d *Decoder) Flush() string {
	if len(d.carry) == 0 {
		return ""
	}
	d.carry = nil
	return "�"
}

// seqLen is the length a lead byte announces, and the valid range of its second byte (the
// Unicode table 3-7 constraints that rule out overlongs and surrogates).
func seqLen(c byte) (n int, lo, hi byte) {
	switch {
	case c >= 0xC2 && c <= 0xDF:
		return 2, 0x80, 0xBF
	case c == 0xE0:
		return 3, 0xA0, 0xBF
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		return 3, 0x80, 0xBF
	case c == 0xED:
		return 3, 0x80, 0x9F
	case c == 0xF0:
		return 4, 0x90, 0xBF
	case c >= 0xF1 && c <= 0xF3:
		return 4, 0x80, 0xBF
	case c == 0xF4:
		return 4, 0x80, 0x8F
	}
	return 0, 0, 0
}

// validPrefix is how many bytes at the start of p form a valid prefix of one sequence (0 when p[0]
// is not a lead byte).
func validPrefix(p []byte) (have, want int) {
	n, lo, hi := seqLen(p[0])
	if n == 0 {
		return 0, 0
	}
	have = 1
	for have < n && have < len(p) {
		c := p[have]
		if have == 1 && (c < lo || c > hi) || have > 1 && (c < 0x80 || c > 0xBF) {
			break
		}
		have++
	}
	return have, n
}

// maximalSubpart is how many bytes one U+FFFD replaces at the start of an ill-formed p.
func maximalSubpart(p []byte) int {
	have, _ := validPrefix(p)
	if have == 0 {
		return 1
	}
	return have
}

// incompleteTail is the length of a trailing sequence that is valid so far but not finished.
func incompleteTail(p []byte) int {
	for k := 1; k <= 3 && k <= len(p); k++ {
		c := p[len(p)-k]
		if c < 0x80 {
			return 0
		}
		if c >= 0xC0 { // the lead byte of the last sequence
			have, want := validPrefix(p[len(p)-k:])
			if have == k && want > k {
				return k
			}
			return 0
		}
	}
	return 0
}
