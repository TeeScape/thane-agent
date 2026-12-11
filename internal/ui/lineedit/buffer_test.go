package lineedit

import (
	"sort"
	"testing"
)

func TestRuneWidth(t *testing.T) {
	cases := []struct {
		r    rune
		want int
	}{
		{'a', 1}, {' ', 1}, {'é', 1},
		{'ก', 1}, {'ำ', 1}, // Thai consonant, SARA AM (spacing)
		{'\u0e31', 0}, {'\u0e34', 0}, {'\u0e35', 0}, {'\u0e48', 0}, {'\u0e49', 0}, {'\u0e4c', 0}, // Thai vowel and tone marks
		{'\u0301', 0},                               // combining acute accent
		{'\u200b', 0}, {'\u200d', 0}, {'\u202e', 0}, // zero-width space, ZWJ, RLO
		{'你', 2}, {'　', 2}, {'あ', 2}, {'한', 2}, {'Ａ', 2}, // CJK, ideographic space, kana, Hangul, fullwidth A
		{'😀', 2}, {'🚀', 2}, {'✅', 2}, {'\U00020000', 2},
		{'→', 1}, {'│', 1}, {'€', 1},
	}
	for _, c := range cases {
		if got := runeWidth(c.r); got != c.want {
			t.Errorf("runeWidth(%q U+%04X) = %d, want %d", c.r, c.r, got, c.want)
		}
	}
	if cellWidth('\t') != tabWidth || cellWidth('\x1b') != 2 || cellWidth('\u0085') != 1 {
		t.Error("cellWidth of special characters")
	}
	if !attaches('\u0e48') || attaches('ก') || attaches('\n') || attaches('\t') {
		t.Error("attaches")
	}
}

func TestWideRangesSorted(t *testing.T) {
	if !sort.SliceIsSorted(wideRanges, func(i, j int) bool { return wideRanges[i][0] < wideRanges[j][0] }) {
		t.Fatal("wideRanges not sorted")
	}
	for i, r := range wideRanges {
		if r[0] > r[1] || (i > 0 && wideRanges[i-1][1] >= r[0]) {
			t.Fatalf("bad or overlapping range %x", r)
		}
	}
}

func buf(s string, pos int) *buffer {
	b := &buffer{text: []rune(s), pos: pos}
	if pos < 0 {
		b.pos = len(b.text)
	}
	return b
}

func check(t *testing.T, what string, b *buffer, text string, pos int) {
	t.Helper()
	if b.String() != text || b.pos != pos {
		t.Errorf("%s: got (%q, %d), want (%q, %d)", what, b.String(), b.pos, text, pos)
	}
}

func TestBufferThaiClusters(t *testing.T) {
	// "ที่นี่" is ท, U+0E35, U+0E48, น, U+0E35, U+0E48: two clusters of three runes.
	const s = "ที่นี่"
	b := buf(s, -1)
	b.left()
	check(t, "left over a cluster", b, s, 3)
	b.left()
	check(t, "left to start", b, s, 0)
	b.right()
	check(t, "right over a cluster", b, s, 3)
	b.delete()
	check(t, "delete removes the whole cluster", b, "ที่", 3)
	b.backspace()
	check(t, "backspace removes only the last mark", b, "ที", 2)
	b.backspace()
	check(t, "backspace again", b, "ท", 1)

	// Typing a mark after a consonant joins its cluster.
	b = buf("ก", -1)
	b.insert('\u0e48')
	check(t, "insert mark", b, "ก่", 2)
	b.left()
	check(t, "left over consonant+mark", b, "ก่", 0)

	// The cursor never lands inside a cluster, even when asked to.
	b = buf("ก่า", 1)
	b.snap()
	check(t, "snap", b, "ก่า", 2)
}

func TestBufferEditing(t *testing.T) {
	b := buf("hello world", 5)
	b.killToEnd()
	check(t, "Ctrl-K", b, "hello", 5)
	b.insert([]rune(" there")...)
	b.home()
	check(t, "home", b, "hello there", 0)
	b.end()
	check(t, "end", b, "hello there", 11)
	b.killWordBack()
	check(t, "Ctrl-W", b, "hello ", 6)
	b.killWordBack()
	check(t, "Ctrl-W over spaces", b, "", 0)

	b = buf("one two-three", 0)
	b.wordRight()
	check(t, "word right", b, "one two-three", 3)
	b.wordRight()
	check(t, "word right 2", b, "one two-three", 7)
	b.wordLeft()
	check(t, "word left", b, "one two-three", 4)
	b.killWordForward()
	check(t, "Alt-D", b, "one -three", 4)

	b = buf("abc", 2)
	b.killToStart()
	check(t, "Ctrl-U", b, "c", 0)

	// Nothing to do at the edges.
	b = buf("", 0)
	b.left()
	b.right()
	b.backspace()
	b.delete()
	b.killWordBack()
	b.killToEnd()
	check(t, "empty", b, "", 0)
}

func TestBufferMultiLine(t *testing.T) {
	b := buf("first\nsecond\nx", -1)
	b.home()
	check(t, "home stays on its line", b, "first\nsecond\nx", 13)
	if !b.up() {
		t.Fatal("up failed")
	}
	check(t, "up", b, "first\nsecond\nx", 6)
	b.end()
	check(t, "end of middle line", b, "first\nsecond\nx", 12)
	b.up()
	check(t, "up clamps to shorter line", b, "first\nsecond\nx", 5)
	if b.up() {
		t.Error("up on the first line should report false")
	}
	b.down()
	check(t, "down keeps column", b, "first\nsecond\nx", 11)
	b.down()
	check(t, "down to short last line", b, "first\nsecond\nx", 14)
	if b.down() {
		t.Error("down on the last line should report false")
	}

	// Ctrl-K at the end of a line joins the next line, Ctrl-U stops at the
	// line start.
	b = buf("ab\ncd", 2)
	b.killToEnd()
	check(t, "join lines", b, "abcd", 2)
	b = buf("ab\ncd", 4)
	b.killToStart()
	check(t, "Ctrl-U on second line", b, "ab\nd", 3)

	// Columns are display columns: wide characters count twice.
	// From column 3 ("abc|de") the closest boundary above that does not
	// pass column 3 is after 你 (column 2).
	b = buf("你好x\nabcde", 7)
	b.up()
	check(t, "up by display column", b, "你好x\nabcde", 1)
}
