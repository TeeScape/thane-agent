package lineedit

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

type keyKind int

const (
	keyNone            keyKind = iota // consumed input that does nothing (unknown sequence, invalid byte)
	keyRune                           // a printable character, in key.r
	keyPaste                          // bracketed paste, text in key.text
	keyEnter                          // submit (or continue after a trailing backslash)
	keyNewline                        // insert a line break: Ctrl-J, Alt-Enter
	keyTab                            // insert a tab
	keyBackspace                      // Backspace, Ctrl-H
	keyDelete                         // Delete
	keyLeft                           // ←, Ctrl-B
	keyRight                          // →, Ctrl-F
	keyUp                             // ↑, Ctrl-P
	keyDown                           // ↓, Ctrl-N
	keyHome                           // Home, Ctrl-A
	keyEnd                            // End, Ctrl-E
	keyWordLeft                       // Alt-B, Ctrl-←, Alt-←
	keyWordRight                      // Alt-F, Ctrl-→, Alt-→
	keyKillToStart                    // Ctrl-U
	keyKillToEnd                      // Ctrl-K
	keyKillWordBack                   // Ctrl-W, Alt-Backspace
	keyKillWordForward                // Alt-D
	keyInterrupt                      // Ctrl-C
	keyEOF                            // Ctrl-D
	keyClear                          // Ctrl-L
	keyEsc                            // a lone Escape
	keyPasteStart                     // internal: start of a bracketed paste
)

type key struct {
	kind keyKind
	r    rune   // keyRune
	text string // keyPaste
}

// Bracketed paste: the terminal wraps pasted text in these markers, so
// newlines in it can be inserted instead of submitting the line.
var pasteEnd = []byte("\x1b[201~")

// decoder turns the bytes a terminal sends into keys. Input may arrive in
// arbitrary pieces: an incomplete escape sequence or UTF-8 character is
// kept until the rest arrives (or flush is called after a pause).
type decoder struct {
	buf     []byte // undecoded input
	pasting bool   // inside a bracketed paste
	paste   []byte // paste text so far
}

// pending reports whether the decoder holds an incomplete key that a short
// pause should resolve (see flush). Inside a paste it waits for the end
// marker instead.
func (d *decoder) pending() bool { return !d.pasting && len(d.buf) > 0 }

// feed decodes as many keys as possible from the input so far plus b.
func (d *decoder) feed(b []byte) []key {
	d.buf = append(d.buf, b...)
	var keys []key
	for len(d.buf) > 0 {
		if d.pasting {
			i := bytes.Index(d.buf, pasteEnd)
			if i < 0 {
				// Keep back what may be the start of a split end marker.
				keep := partialSuffix(d.buf, pasteEnd)
				d.paste = append(d.paste, d.buf[:len(d.buf)-keep]...)
				d.buf = append([]byte(nil), d.buf[len(d.buf)-keep:]...)
				return keys
			}
			d.paste = append(d.paste, d.buf[:i]...)
			d.buf = d.buf[i+len(pasteEnd):]
			keys = append(keys, key{kind: keyPaste, text: string(d.paste)})
			d.pasting, d.paste = false, nil
			continue
		}
		k, n := decodeOne(d.buf)
		if n == 0 {
			break // incomplete: wait for more input
		}
		d.buf = d.buf[n:]
		switch k.kind {
		case keyPasteStart:
			d.pasting = true
		case keyNone:
		default:
			keys = append(keys, k)
		}
	}
	if len(d.buf) == 0 {
		d.buf = nil
	}
	return keys
}

// flush is called when no input followed an incomplete key for a while: a
// waiting Escape was a lone Esc press, a partial UTF-8 character is
// dropped. The rest of the input is decoded normally.
func (d *decoder) flush() []key {
	if !d.pending() {
		return nil
	}
	var keys []key
	if d.buf[0] == 0x1b {
		keys = append(keys, key{kind: keyEsc})
	}
	d.buf = d.buf[1:]
	return append(keys, d.feed(nil)...)
}

// partialSuffix returns the length of the longest suffix of b that is a
// proper prefix of marker.
func partialSuffix(b, marker []byte) int {
	for n := min(len(marker)-1, len(b)); n > 0; n-- {
		if bytes.HasPrefix(marker, b[len(b)-n:]) {
			return n
		}
	}
	return 0
}

// decodeOne decodes the key at the start of b and returns it with the
// number of bytes it used; 0 bytes means b holds only the start of a key.
func decodeOne(b []byte) (key, int) {
	c := b[0]
	switch {
	case c == 0x1b:
		return decodeEscape(b)
	case c < 0x20 || c == 0x7f:
		return key{kind: controlKeys[c]}, 1
	}
	if !utf8.FullRune(b) {
		return key{}, 0
	}
	r, size := utf8.DecodeRune(b)
	if r == utf8.RuneError && size == 1 {
		return key{kind: keyNone}, 1 // invalid byte: skip it
	}
	if r >= 0x80 && r < 0xa0 {
		return key{kind: keyNone}, size // C1 control character
	}
	return key{kind: keyRune, r: r}, size
}

// controlKeys maps single control bytes to keys; unlisted ones are ignored.
var controlKeys = map[byte]keyKind{
	0x01: keyHome,         // Ctrl-A
	0x02: keyLeft,         // Ctrl-B
	0x03: keyInterrupt,    // Ctrl-C
	0x04: keyEOF,          // Ctrl-D
	0x05: keyEnd,          // Ctrl-E
	0x06: keyRight,        // Ctrl-F
	0x08: keyBackspace,    // Ctrl-H
	0x09: keyTab,          // Tab
	0x0a: keyNewline,      // Ctrl-J
	0x0b: keyKillToEnd,    // Ctrl-K
	0x0c: keyClear,        // Ctrl-L
	0x0d: keyEnter,        // Enter
	0x0e: keyDown,         // Ctrl-N
	0x10: keyUp,           // Ctrl-P
	0x15: keyKillToStart,  // Ctrl-U
	0x17: keyKillWordBack, // Ctrl-W
	0x7f: keyBackspace,    // Backspace
}

// decodeEscape decodes a sequence starting with ESC: CSI (ESC [), SS3
// (ESC O) or Alt+key (ESC x).
func decodeEscape(b []byte) (key, int) {
	if len(b) < 2 {
		return key{}, 0
	}
	switch b[1] {
	case '[':
		return decodeCSI(b)
	case 'O':
		if len(b) < 3 {
			return key{}, 0
		}
		return key{kind: ss3Keys[b[2]]}, 3
	case '\r', '\n':
		return key{kind: keyNewline}, 2 // Alt-Enter
	case 0x7f, 0x08:
		return key{kind: keyKillWordBack}, 2 // Alt-Backspace
	case 'b', 'B':
		return key{kind: keyWordLeft}, 2
	case 'f', 'F':
		return key{kind: keyWordRight}, 2
	case 'd', 'D':
		return key{kind: keyKillWordForward}, 2
	case 0x1b:
		return key{kind: keyEsc}, 1 // the first of two Escapes was a lone Esc
	}
	return key{kind: keyNone}, 2 // other Alt+key combinations are ignored
}

// ss3Keys are the keys sent as ESC O x (arrows and Home/End in the
// terminal's "application" mode).
var ss3Keys = map[byte]keyKind{
	'A': keyUp, 'B': keyDown, 'C': keyRight, 'D': keyLeft, 'H': keyHome, 'F': keyEnd,
}

// maxCSI bounds the length of a control sequence; longer input without a
// final byte is garbage and is dropped.
const maxCSI = 32

// decodeCSI decodes ESC [ parameters intermediates final.
func decodeCSI(b []byte) (key, int) {
	i := 2
	for i < len(b) && b[i] >= 0x30 && b[i] <= 0x3f { // parameter bytes: digits ; < = > ?
		i++
	}
	params := string(b[2:i])
	for i < len(b) && b[i] >= 0x20 && b[i] <= 0x2f { // intermediate bytes
		i++
	}
	if i >= len(b) {
		if i > maxCSI {
			return key{kind: keyNone}, i
		}
		return key{}, 0
	}
	final := b[i]
	n := i + 1
	if final < 0x40 || final > 0x7e {
		return key{kind: keyNone}, i // malformed: drop what came before the odd byte
	}
	first, mod, _ := strings.Cut(params, ";")
	// A modifier parameter (ESC [ 1 ; 5 C) means Ctrl/Alt was held: 3 Alt,
	// 5 Ctrl, 7 Ctrl+Alt. Those turn ← → into word movement.
	word := mod == "3" || mod == "5" || mod == "7"
	switch final {
	case 'A':
		return key{kind: keyUp}, n
	case 'B':
		return key{kind: keyDown}, n
	case 'C':
		if word {
			return key{kind: keyWordRight}, n
		}
		return key{kind: keyRight}, n
	case 'D':
		if word {
			return key{kind: keyWordLeft}, n
		}
		return key{kind: keyLeft}, n
	case 'H':
		return key{kind: keyHome}, n
	case 'F':
		return key{kind: keyEnd}, n
	case '~':
		switch first {
		case "1", "7":
			return key{kind: keyHome}, n
		case "4", "8":
			return key{kind: keyEnd}, n
		case "3":
			return key{kind: keyDelete}, n
		case "200":
			return key{kind: keyPasteStart}, n
		}
	}
	return key{kind: keyNone}, n // F-keys, Insert, PgUp/PgDn, stray paste end, ...
}
