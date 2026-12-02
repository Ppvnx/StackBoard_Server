package github

// Clip is JavaScript's s.slice(0, n): the first n UTF-16 code units. It never splits a character (JS
// would leave half a surrogate pair; Go stops before it, so the text stays valid UTF-8 for JSON).
func Clip(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

// JSLen is s.length: UTF-16 code units.
func JSLen(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}
