package ui

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ANSI SGR parameters used by thane.
const (
	sgrBold   = "1"
	sgrDim    = "2"
	sgrRed    = "31"
	sgrGreen  = "32"
	sgrYellow = "33"
	sgrCyan   = "36"
	sgrReset  = "\x1b[0m"
)

// styles paints text with ANSI colours when on is true and returns it
// unchanged otherwise. Callers paint one line at a time, so a style never
// spans a newline.
type styles struct{ on bool }

func (s styles) paint(code, text string) string {
	if !s.on || code == "" || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + sgrReset
}

// open starts a style that the caller ends with sgrReset ("" when off).
func (s styles) open(code string) string {
	if !s.on || code == "" {
		return ""
	}
	return "\x1b[" + code + "m"
}

func (s styles) bold(t string) string   { return s.paint(sgrBold, t) }
func (s styles) dim(t string) string    { return s.paint(sgrDim, t) }
func (s styles) red(t string) string    { return s.paint(sgrRed, t) }
func (s styles) green(t string) string  { return s.paint(sgrGreen, t) }
func (s styles) yellow(t string) string { return s.paint(sgrYellow, t) }
func (s styles) cyan(t string) string   { return s.paint(sgrCyan, t) }

// clean makes untrusted text safe to print on a terminal. CRLF becomes LF;
// every other control character except newline and tab, the C1 controls,
// invalid UTF-8 and the Unicode bidi override/isolate characters are shown
// in a visible form instead of being sent raw. Without this, model output
// or file contents could move the cursor, recolour or hide parts of the
// screen (for example the command shown in an approval prompt), set the
// window title or write the clipboard (OSC 52).
func clean(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s { // invalid UTF-8 bytes arrive as utf8.RuneError (U+FFFD)
		b.WriteString(cleanRune(r))
	}
	return b.String()
}

// cleanRune returns how r is displayed.
func cleanRune(r rune) string {
	switch {
	case r == '\n' || r == '\t':
		return string(r)
	case r < 0x20:
		return "^" + string(r+'@') // caret notation: ESC is ^[, CR is ^M
	case r == 0x7f:
		return "^?"
	case r >= 0x80 && r < 0xa0, isBidiControl(r):
		return fmt.Sprintf("<U+%04X>", r)
	}
	return string(r)
}

// isBidiControl reports the explicit bidi embedding, override and isolate
// characters that can make text display in a different order than it is
// stored ("Trojan Source", CVE-2021-42574).
func isBidiControl(r rune) bool {
	return (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

// clip shortens s to at most n runes, marking the cut with "…".
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j] + "…"
		}
		i++
	}
	return s
}

// oneLine shows the line breaks of s as " ↵ " so it fits on one line.
func oneLine(s string) string {
	return strings.ReplaceAll(s, "\n", " ↵ ")
}

// firstLine returns s up to its first line break.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// human formats a token count compactly: 950, 1.2k, 200k, 1M.
func human(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e3), ".0") + "k"
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
}

// lineOut writes to an output stream and remembers whether the last thing
// written left the cursor in the middle of a line, so the next block can
// start on a fresh line. Callers put sgrReset before "\n", never after it.
// Write errors are ignored: there is nowhere better to report them.
type lineOut struct {
	w   io.Writer
	mid bool
}

func (l *lineOut) write(s string) {
	if s == "" {
		return
	}
	io.WriteString(l.w, s)
	l.mid = !strings.HasSuffix(s, "\n")
}

// endLine moves to the start of a line if the cursor is not there already.
func (l *lineOut) endLine() {
	if l.mid {
		l.write("\n")
	}
}

// line writes s as a line of its own.
func (l *lineOut) line(s string) {
	l.endLine()
	l.write(s + "\n")
}
