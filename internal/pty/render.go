package pty

// RenderText flattens a raw PTY buffer to the screen text a reader sees (?format=text).
// ponytail: an ANSI strip, not an emulator — redraw frames stack instead of overwriting, and the
// ghost-autosuggestion label (lib/render_buffer.ts) is not applied. Port a VT emulator here
// (charmbracelet/x/vt needs its faint attribute) when a consumer of ?format=text moves to Go.
func RenderText(data string, cols, rows int) string {
	return StripAnsiForScan(data)
}
