package lineedit

import (
	"strings"
	"testing"
)

// drawOn draws text with the cursor at pos on a fresh vt.
func drawOn(t *testing.T, width int, prompt, text string, pos int) *vt {
	t.Helper()
	v := newVT(t, width)
	var r renderer
	rs := []rune(text)
	if pos < 0 {
		pos = len(rs)
	}
	v.write(r.draw(prompt, rs, pos, width))
	return v
}

func TestRenderLayout(t *testing.T) {
	cases := []struct {
		name   string
		width  int
		prompt string
		text   string
		pos    int // -1 = end
		screen []string
		cursor point
	}{
		{"ascii", 20, "> ", "hello", -1, []string{"> hello"}, point{0, 7}},
		{"ascii mid", 20, "> ", "hello", 3, []string{"> hello"}, point{0, 5}},
		{"empty", 20, "> ", "", -1, []string{">"}, point{0, 2}},
		{"thai marks take no columns", 20, "> ", "สวัสดี", -1, []string{"> สวัสดี"}, point{0, 6}},
		{"thai cursor before cluster", 20, "> ", "สวัสดี", 4, []string{"> สวัสดี"}, point{0, 5}},
		{"cjk is two columns", 20, "> ", "你好", -1, []string{"> 你好"}, point{0, 6}},
		{"cjk cursor", 20, "> ", "你好", 1, []string{"> 你好"}, point{0, 4}},
		{"wraps", 10, "> ", "abcdefghijkl", -1, []string{"> abcdefgh", "ijkl"}, point{1, 4}},
		{"exact fill moves to next row", 10, "> ", "abcdefgh", -1, []string{"> abcdefgh"}, point{1, 0}},
		{"cursor on wrapped row", 10, "> ", "abcdefghijkl", 9, []string{"> abcdefgh", "ijkl"}, point{1, 1}},
		{"wide char at margin wraps", 10, "> ", "abcdefg你", -1, []string{"> abcdefg", "你"}, point{1, 2}},
		{"cursor on wrapped wide char", 10, "> ", "abcdefg你", 7, []string{"> abcdefg", "你"}, point{1, 0}},
		{"multi-line indents", 20, "> ", "line1\nline2", -1, []string{"> line1", "  line2"}, point{1, 7}},
		{"multi-line cursor on first line", 20, "> ", "line1\nline2", 2, []string{"> line1", "  line2"}, point{0, 4}},
		{"tab as spaces", 20, "> ", "a\tb", -1, []string{"> a    b"}, point{0, 8}},
		{"control chars visible", 20, "> ", "a\x1b[2Jb", -1, []string{"> a^[[2Jb"}, point{0, 9}},
		{"coloured prompt", 20, "\x1b[1;34m>\x1b[0m ", "hi", -1, []string{"> hi"}, point{0, 4}},
		{"multi-line prompt", 20, "status\n> ", "hi", -1, []string{"status", "> hi"}, point{1, 4}},
		{"format chars hidden", 20, "> ", "a\u200db\u202ec", -1, []string{"> abc"}, point{0, 5}},
	}
	for _, c := range cases {
		v := drawOn(t, c.width, c.prompt, c.text, c.pos)
		if got := v.screen(); strings.Join(got, "|") != strings.Join(c.screen, "|") {
			t.Errorf("%s: screen %q, want %q", c.name, got, c.screen)
		}
		if v.cursor() != c.cursor {
			t.Errorf("%s: cursor %v, want %v", c.name, v.cursor(), c.cursor)
		}
	}
}

// TestRedrawSequence draws a series of states on one terminal, the way an
// editing session does, and checks nothing is left over from earlier ones.
func TestRedrawSequence(t *testing.T) {
	v := newVT(t, 10)
	var r renderer
	steps := []struct {
		text   string
		pos    int
		screen []string
		cursor point
	}{
		{"", 0, []string{">"}, point{0, 2}},
		{"abcdefghijklmnopqrst", 20, []string{"> abcdefgh", "ijklmnopqr", "st"}, point{2, 2}},
		{"abcdefghijklmnopqrst", 3, []string{"> abcdefgh", "ijklmnopqr", "st"}, point{0, 5}},
		{"ab\ncd\nef", 1, []string{"> ab", "  cd", "  ef"}, point{0, 3}},
		{"ab\ncd\nef", 7, []string{"> ab", "  cd", "  ef"}, point{2, 3}},
		{"x", 1, []string{"> x"}, point{0, 3}},
		{"abcdefgh", 8, []string{"> abcdefgh"}, point{1, 0}},
		{"abcdefgh", 0, []string{"> abcdefgh"}, point{0, 2}},
		{"", 0, []string{">"}, point{0, 2}},
	}
	for i, s := range steps {
		v.write(r.draw("> ", []rune(s.text), s.pos, 10))
		if got := v.screen(); strings.Join(got, "|") != strings.Join(s.screen, "|") {
			t.Errorf("step %d: screen %q, want %q", i, got, s.screen)
		}
		if v.cursor() != s.cursor {
			t.Errorf("step %d: cursor %v, want %v", i, v.cursor(), s.cursor)
		}
	}
	// finish leaves the cursor at the start of the row after the text.
	v.write(r.finish("> ", []rune("abc\ndef"), 10, ""))
	if v.cursor() != (point{2, 0}) {
		t.Errorf("after finish: cursor %v", v.cursor())
	}
	// ... and does not add an empty row when the text ended at the margin.
	v2 := newVT(t, 10)
	var r2 renderer
	v2.write(r2.finish("> ", []rune("abcdefgh"), 10, ""))
	if v2.cursor() != (point{1, 0}) {
		t.Errorf("finish at margin: cursor %v", v2.cursor())
	}
}

func TestEscapeLen(t *testing.T) {
	cases := map[string]int{
		"\x1b[0m rest":            4,
		"\x1b[1;34mX":             7,
		"\x1b]8;;http://x\x07txt": 14,
		"\x1b]0;title\x1b\\x":     11,
		"\x1b(B":                  2,
		"\x1b":                    1,
		"\x1b[12":                 4,
	}
	for s, want := range cases {
		if got := escapeLen(s); got != want {
			t.Errorf("escapeLen(%q) = %d, want %d", s, got, want)
		}
	}
}
