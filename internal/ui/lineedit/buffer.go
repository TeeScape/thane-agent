package lineedit

import (
	"slices"
	"unicode"
)

// buffer is the text being edited and the cursor position in it. pos is an
// index into text and always sits on a character boundary: never between a
// base character and the combining marks drawn on it (so ← over "กี่"
// moves past all three runes at once).
type buffer struct {
	text []rune
	pos  int
}

func (b *buffer) String() string { return string(b.text) }

// set replaces the text and puts the cursor at its end.
func (b *buffer) set(s string) {
	b.text = []rune(s)
	b.pos = len(b.text)
}

// boundary reports whether the cursor may sit at index i.
func (b *buffer) boundary(i int) bool {
	return i <= 0 || i >= len(b.text) || !attaches(b.text[i])
}

// snap moves the cursor forward to the next boundary.
func (b *buffer) snap() {
	for !b.boundary(b.pos) {
		b.pos++
	}
}

// clusterEnd returns the end of the character (base + marks) starting at i.
func (b *buffer) clusterEnd(i int) int {
	if i >= len(b.text) {
		return len(b.text)
	}
	i++
	for !b.boundary(i) {
		i++
	}
	return i
}

// remove deletes text[from:to] and puts the cursor at from.
func (b *buffer) remove(from, to int) {
	if from >= to {
		return
	}
	b.text = slices.Delete(b.text, from, to)
	b.pos = from
	b.snap()
}

func (b *buffer) insert(rs ...rune) {
	b.text = slices.Insert(b.text, b.pos, rs...)
	b.pos += len(rs)
	b.snap()
}

func (b *buffer) left() {
	if b.pos == 0 {
		return
	}
	b.pos--
	for !b.boundary(b.pos) {
		b.pos--
	}
}

func (b *buffer) right() { b.pos = b.clusterEnd(b.pos) }

// backspace deletes the rune before the cursor. After a base character
// with marks that is only the last mark, which is what Thai typists expect
// (ก, then the tone mark U+0E48, then Backspace leaves ก).
func (b *buffer) backspace() {
	if b.pos > 0 {
		b.remove(b.pos-1, b.pos)
	}
}

// delete deletes the whole character under the cursor.
func (b *buffer) delete() { b.remove(b.pos, b.clusterEnd(b.pos)) }

func (b *buffer) lineStart(i int) int {
	for i > 0 && b.text[i-1] != '\n' {
		i--
	}
	return i
}

func (b *buffer) lineEnd(i int) int {
	for i < len(b.text) && b.text[i] != '\n' {
		i++
	}
	return i
}

func (b *buffer) home() {
	b.pos = b.lineStart(b.pos)
	b.snap()
}

func (b *buffer) end() { b.pos = b.lineEnd(b.pos) }

// killToStart deletes from the start of the line to the cursor (Ctrl-U).
func (b *buffer) killToStart() { b.remove(b.lineStart(b.pos), b.pos) }

// killToEnd deletes from the cursor to the end of the line (Ctrl-K); at the
// end of a line it joins the next line.
func (b *buffer) killToEnd() {
	e := b.lineEnd(b.pos)
	if e == b.pos && e < len(b.text) {
		e++
	}
	b.remove(b.pos, e)
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || attaches(r)
}

// wordStart is where Alt-B / Ctrl-← go: the start of the word before the
// cursor.
func (b *buffer) wordStart() int {
	i := b.pos
	for i > 0 && !isWordRune(b.text[i-1]) {
		i--
	}
	for i > 0 && isWordRune(b.text[i-1]) {
		i--
	}
	return i
}

// wordEnd is where Alt-F / Ctrl-→ go: the end of the word after the cursor.
func (b *buffer) wordEnd() int {
	i := b.pos
	for i < len(b.text) && !isWordRune(b.text[i]) {
		i++
	}
	for i < len(b.text) && isWordRune(b.text[i]) {
		i++
	}
	return i
}

func (b *buffer) wordLeft() {
	b.pos = b.wordStart()
	b.snap()
}

func (b *buffer) wordRight() {
	b.pos = b.wordEnd()
	b.snap()
}

// killWordBack deletes the whitespace-delimited word before the cursor
// (Ctrl-W, like the shell's unix-word-rubout).
func (b *buffer) killWordBack() {
	i := b.pos
	for i > 0 && unicode.IsSpace(b.text[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(b.text[i-1]) {
		i--
	}
	b.remove(i, b.pos)
}

// killWordForward deletes to the end of the next word (Alt-D).
func (b *buffer) killWordForward() { b.remove(b.pos, b.wordEnd()) }

// columns is the display width of text[from:to].
func (b *buffer) columns(from, to int) int {
	w := 0
	for _, r := range b.text[from:to] {
		w += cellWidth(r)
	}
	return w
}

// columnIn returns the boundary in the line starting at start that is
// closest to display column col without passing it.
func (b *buffer) columnIn(start, col int) int {
	i, w, end := start, 0, b.lineEnd(start)
	for i < end {
		j := b.clusterEnd(i)
		cw := b.columns(i, j)
		if w+cw > col {
			break
		}
		w += cw
		i = j
	}
	return i
}

// up moves the cursor to the line above, keeping its column. It reports
// false on the first line (the caller then goes back in history).
func (b *buffer) up() bool {
	start := b.lineStart(b.pos)
	if start == 0 {
		return false
	}
	col := b.columns(start, b.pos)
	b.pos = b.columnIn(b.lineStart(start-1), col)
	return true
}

// down moves the cursor to the line below. It reports false on the last
// line.
func (b *buffer) down() bool {
	end := b.lineEnd(b.pos)
	if end >= len(b.text) {
		return false
	}
	col := b.columns(b.lineStart(b.pos), b.pos)
	b.pos = b.columnIn(end+1, col)
	return true
}
