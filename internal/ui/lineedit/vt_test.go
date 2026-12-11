package lineedit

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// vt is a tiny terminal emulator for tests: it understands exactly the
// output the editor produces (printable text with auto-wrap and pending
// wrap, CR, LF, cursor up/right, erase below, clear screen) and fails the
// test on anything else, so the editor cannot start writing sequences the
// tests do not check.
type vt struct {
	t        *testing.T
	width    int
	cells    [][]string // "" = blank; wide characters occupy their cell and a "\x00" filler
	row, col int
	pending  bool // the last column was written; the next glyph wraps first
}

func newVT(t *testing.T, width int) *vt { return &vt{t: t, width: width} }

func (v *vt) Write(p []byte) (int, error) {
	v.write(string(p))
	return len(p), nil
}

func (v *vt) line(r int) []string {
	for len(v.cells) <= r {
		v.cells = append(v.cells, make([]string, v.width))
	}
	return v.cells[r]
}

func (v *vt) write(s string) {
	for len(s) > 0 {
		switch s[0] {
		case '\r':
			v.col, v.pending = 0, false
			s = s[1:]
			continue
		case '\n':
			v.row++
			v.pending = false
			s = s[1:]
			continue
		case 0x1b:
			s = v.escape(s)
			continue
		}
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			v.t.Fatalf("vt: raw control character %U written to the terminal", r)
		}
		w := runeWidth(r)
		if w == 0 { // combining: draw on the previous cell
			c := v.col - 1
			if v.pending {
				c = v.width - 1
			}
			if c >= 0 {
				l := v.line(v.row)
				for c > 0 && l[c] == "\x00" {
					c--
				}
				l[c] += string(r)
			}
			continue
		}
		if v.pending || v.col+w > v.width {
			v.row++
			v.col, v.pending = 0, false
		}
		l := v.line(v.row)
		l[v.col] = string(r)
		if w == 2 {
			l[v.col+1] = "\x00"
		}
		v.col += w
		if v.col >= v.width {
			v.col, v.pending = v.width-1, true
		}
	}
}

// escape handles one CSI sequence at the start of s and returns the rest.
func (v *vt) escape(s string) string {
	if len(s) < 3 || s[1] != '[' {
		v.t.Fatalf("vt: unsupported escape %q", s)
	}
	i := 2
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ';' || s[i] == '?') {
		i++
	}
	if i >= len(s) {
		v.t.Fatalf("vt: unterminated escape %q", s)
	}
	params, final := s[2:i], s[i]
	n := 1
	if p, err := strconv.Atoi(params); err == nil {
		n = p
	}
	switch {
	case final == 'A':
		v.row = max(v.row-n, 0)
		v.pending = false
	case final == 'C':
		v.col = min(v.col+n, v.width-1)
		v.pending = false
	case final == 'J' && params == "":
		l := v.line(v.row)
		for c := v.col; c < v.width; c++ {
			l[c] = ""
		}
		if v.row+1 < len(v.cells) {
			v.cells = v.cells[:v.row+1]
		}
	case final == 'J' && params == "2":
		v.cells = nil
	case final == 'H' && params == "":
		v.row, v.col, v.pending = 0, 0, false
	case final == 'm', params == "?2004" && (final == 'h' || final == 'l'):
		// colours, bracketed paste mode: no effect on layout
	default:
		v.t.Fatalf("vt: unsupported sequence %q", s[:i+1])
	}
	return s[i+1:]
}

// screen returns the visible lines, trailing blanks removed.
func (v *vt) screen() []string {
	var out []string
	for _, l := range v.cells {
		var b strings.Builder
		for _, c := range l {
			switch c {
			case "\x00":
			case "":
				b.WriteByte(' ')
			default:
				b.WriteString(c)
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

func (v *vt) cursor() point { return point{v.row, v.col} }

func TestVTSelfCheck(t *testing.T) {
	v := newVT(t, 4)
	v.write("abcdef\r\n你好x\x1b[1A\r\x1b[2C")
	want := []string{"abcd", "ef", "你好", "x"}
	if got := v.screen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("screen %q, want %q", got, want)
	}
	if v.cursor() != (point{2, 2}) {
		t.Fatalf("cursor %v", v.cursor())
	}
}
