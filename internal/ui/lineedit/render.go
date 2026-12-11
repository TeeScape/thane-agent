package lineedit

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Terminal control sequences the editor writes.
const (
	pasteOn     = "\x1b[?2004h" // ask the terminal to bracket pastes
	pasteOff    = "\x1b[?2004l"
	clearScreen = "\x1b[H\x1b[2J"
	clearBelow  = "\x1b[J" // erase from the cursor to the end of the screen
)

func cursorUp(n int) string    { return "\x1b[" + strconv.Itoa(n) + "A" }
func cursorRight(n int) string { return "\x1b[" + strconv.Itoa(n) + "C" }

type point struct{ row, col int }

// painter builds the bytes that draw text on a terminal `width` columns
// wide and tracks where each glyph lands, wrapping exactly as the terminal
// does. Rows count from the prompt's first row.
type painter struct {
	b        *strings.Builder
	width    int
	row, col int // col == width: the last column was just written (the terminal's pending wrap)
}

// next returns where a glyph of width w would be drawn.
func (p *painter) next(w int) point {
	if p.col >= p.width || p.col+w > p.width {
		return point{p.row + 1, 0}
	}
	return point{p.row, p.col}
}

// put writes one glyph of width w (0, 1 or 2). A glyph that does not fit
// on the current row goes to the next one; the terminal does the same on
// its own (auto-wrap), so no line break is written.
func (p *painter) put(s string, w int) {
	if w > 0 && p.col+w > p.width {
		p.row++
		p.col = 0
	}
	p.b.WriteString(s)
	p.col += w
}

func (p *painter) newline() {
	p.b.WriteString("\r\n")
	p.row++
	p.col = 0
}

// rune draws one character of the buffer. Characters that could change
// the terminal's state are drawn as visible text instead: control
// characters in caret notation (ESC as ^[), C1 controls as "?". Invisible
// format characters (zero-width joiners, direction marks) are not sent at
// all. The widths used here are the ones cellWidth reports.
func (p *painter) rune(r rune) {
	switch {
	case r == '\t':
		for i := 0; i < tabWidth; i++ {
			p.put(" ", 1)
		}
	case r < 0x20 || r == 0x7f:
		p.put("^", 1)
		p.put(string(r^0x40), 1)
	case r >= 0x80 && r < 0xa0:
		p.put("?", 1)
	case unicode.Is(unicode.Cf, r):
	default:
		p.put(string(r), runeWidth(r))
	}
}

// prompt draws the prompt. It comes from thane itself, so its escape
// sequences (colours) are passed through; they take no columns.
func (p *painter) prompt(s string) {
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			n := escapeLen(s[i:])
			p.b.WriteString(s[i : i+n])
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '\n' {
			p.newline()
		} else {
			p.rune(r)
		}
		i += size
	}
}

// escapeLen returns the length of the escape sequence at the start of s:
// CSI (ESC [ ... final), OSC (ESC ] ... BEL or ESC \), or ESC + one byte.
func escapeLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	return 2
}

// firstCell is the width of the first cell of r as drawn: where the cursor
// goes when it sits on r.
func firstCell(r rune) int {
	if r == '\n' {
		return 0
	}
	if r < 0x20 || r == 0x7f {
		return 1 // a tab (spaces) or a control character (^X): narrow cells
	}
	return cellWidth(r) // 0 for marks, 2 for wide characters
}

// renderer redraws the prompt and buffer after every change. It remembers
// the row it left the cursor on so the next redraw can go back to the
// prompt's first row.
type renderer struct {
	cursorRow int  // cursor row after the last draw, relative to the prompt's first row
	endFresh  bool // the last draw filled the final row exactly and moved to a new row
}

// draw returns the bytes that redraw everything and place the cursor at
// text[pos]. Continuation lines are indented to line up with the first.
func (r *renderer) draw(prompt string, text []rune, pos, width int) string {
	if width < 2 {
		width = 80
	}
	var b strings.Builder
	b.WriteByte('\r')
	if r.cursorRow > 0 {
		b.WriteString(cursorUp(r.cursorRow))
	}
	b.WriteString(clearBelow)

	p := painter{b: &b, width: width}
	p.prompt(prompt)
	indent := 0
	if p.col < width/2 {
		indent = p.col
	}
	cur := point{p.row, p.col}
	for i, ch := range text {
		if i == pos {
			cur = p.next(firstCell(ch))
		}
		if ch == '\n' {
			p.newline()
			for k := 0; k < indent; k++ {
				p.put(" ", 1)
			}
			continue
		}
		p.rune(ch)
	}
	r.endFresh = false
	if p.col >= width {
		// The last column was just written and the terminal is waiting to
		// wrap. Start the next row explicitly so the positions below hold.
		b.WriteString("\r\n")
		p.row++
		p.col = 0
		r.endFresh = true
	}
	if pos >= len(text) {
		cur = point{p.row, p.col}
	}
	// Move from the end of the text up to the cursor.
	if up := p.row - cur.row; up > 0 {
		b.WriteString(cursorUp(up))
	}
	b.WriteByte('\r')
	if cur.col > 0 {
		b.WriteString(cursorRight(cur.col))
	}
	r.cursorRow = cur.row
	return b.String()
}

// finish draws the text a last time with the cursor at its end, writes
// mark (e.g. "^C") and moves to the start of the next row, leaving the
// terminal ready for whatever is printed next.
func (r *renderer) finish(prompt string, text []rune, width int, mark string) string {
	s := r.draw(prompt, text, len(text), width)
	r.cursorRow = 0
	if mark == "" && r.endFresh {
		return s // already at the start of a fresh row
	}
	return s + mark + "\r\n"
}
