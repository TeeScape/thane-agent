package ui

import "strings"

// lineKind is what a line of model text turned out to be.
type lineKind int

const (
	kindUndecided lineKind = iota // not enough of the line seen yet
	kindPlain
	kindHeading // "# ..." to "###### ..."
	kindFence   // a ``` or ~~~ line that opens or closes a code block
	kindCode    // a line inside a code block
)

// sgr is the style a line of this kind is printed in.
func (k lineKind) sgr() string {
	switch k {
	case kindHeading:
		return sgrBold
	case kindFence:
		return sgrDim
	case kindCode:
		return sgrCyan
	}
	return ""
}

// markdown renders streamed model text with a few Markdown touches:
// headings bold, fence lines dim, code block lines coloured. Each piece of
// text is written when it arrives; only the start of the current line is
// held back (at most a few characters, never more than one line) until
// its kind is known. Inline markup is left as it is.
type markdown struct {
	out     *lineOut
	st      styles
	buf     strings.Builder // output of the current Write, sent in one write
	pending strings.Builder // start of the current line while its kind is undecided
	kind    lineKind        // kind of the current line
	marker  string          // fence marker of the current line (kindFence)
	open    bool            // a style was started on the current line
	inCode  bool            // inside a fenced code block
	fence   string          // the marker that opened the code block
	cr      bool            // saw '\r'; waiting to see whether '\n' follows
}

// Write renders a piece of streamed text.
func (m *markdown) Write(text string) {
	defer m.send()
	for _, r := range text {
		if m.cr {
			m.cr = false
			if r != '\n' {
				m.add("^M") // a lone CR could overwrite the line: show it
			}
		}
		switch r {
		case '\r':
			m.cr = true
		case '\n':
			m.endLine()
		default:
			m.add(cleanRune(r))
		}
	}
}

// emit queues output; send writes it.
func (m *markdown) emit(s string) { m.buf.WriteString(s) }

func (m *markdown) send() {
	m.out.write(m.buf.String())
	m.buf.Reset()
}

// add appends visible text to the current line.
func (m *markdown) add(s string) {
	if m.kind != kindUndecided {
		m.emit(s)
		return
	}
	m.pending.WriteString(s)
	m.decide(false)
}

// decide classifies the held-back line start if it can and, once the kind
// is known, starts the line's style and writes what was held back. final
// means the line is complete.
func (m *markdown) decide(final bool) {
	line := m.pending.String()
	kind, marker := classify(line, m.inCode, m.fence, final)
	if kind == kindUndecided {
		return
	}
	m.kind, m.marker = kind, marker
	m.pending.Reset()
	if line == "" {
		return // empty line: nothing to style
	}
	if code := kind.sgr(); m.st.on && code != "" {
		m.emit(m.st.open(code))
		m.open = true
	}
	m.emit(line)
}

// endLine finishes the current line on a newline.
func (m *markdown) endLine() {
	if m.kind == kindUndecided {
		m.decide(true)
	}
	m.closeStyle()
	m.emit("\n")
	if m.kind == kindFence {
		if m.inCode {
			m.inCode, m.fence = false, ""
		} else {
			m.inCode, m.fence = true, m.marker
		}
	}
	m.kind, m.marker = kindUndecided, ""
}

func (m *markdown) closeStyle() {
	if m.open {
		m.emit(sgrReset)
		m.open = false
	}
}

// Flush writes out a held-back partial line and ends its style so other
// output can follow. The code block state is kept.
func (m *markdown) Flush() {
	defer m.send()
	if m.cr {
		m.cr = false
		m.add("^M")
	}
	if m.kind == kindUndecided && m.pending.Len() > 0 {
		m.decide(true)
	}
	m.closeStyle()
	m.kind, m.marker = kindUndecided, ""
}

// Reset flushes and forgets any open code block (end of a response).
func (m *markdown) Reset() {
	m.Flush()
	m.inCode, m.fence = false, ""
}

// classify decides what kind of line starts with s; final means s is the
// whole line. It returns kindUndecided when more text is needed, which can
// only happen while s is a few characters long (up to three spaces plus a
// partial fence or a run of up to six '#').
func classify(s string, inCode bool, fence string, final bool) (lineKind, string) {
	t := strings.TrimLeft(s, " ")
	if len(s)-len(t) > 3 { // indented four or more: never a fence or heading
		if inCode {
			return kindCode, ""
		}
		return kindPlain, ""
	}
	if mk := fenceMarker(t); mk != "" && (!inCode || mk == fence) {
		return kindFence, mk
	}
	if !final && couldBeFence(t, inCode, fence) {
		return kindUndecided, ""
	}
	if inCode {
		return kindCode, ""
	}
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n >= 1 && n <= 6 {
		if n == len(t) {
			if final {
				return kindHeading, ""
			}
			return kindUndecided, ""
		}
		if t[n] == ' ' || t[n] == '\t' {
			return kindHeading, ""
		}
	}
	return kindPlain, ""
}

var fenceMarkers = []string{"```", "~~~"}

// fenceMarker returns the fence t starts with, or "".
func fenceMarker(t string) string {
	for _, mk := range fenceMarkers {
		if strings.HasPrefix(t, mk) {
			return mk
		}
	}
	return ""
}

// couldBeFence reports whether t may still grow into a fence line (inside a
// code block only the fence that opened it counts).
func couldBeFence(t string, inCode bool, fence string) bool {
	for _, mk := range fenceMarkers {
		if inCode && mk != fence {
			continue
		}
		if len(t) < len(mk) && strings.HasPrefix(mk, t) {
			return true
		}
	}
	return false
}
