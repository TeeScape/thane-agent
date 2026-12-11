package lineedit

import (
	"reflect"
	"strings"
	"testing"
)

func kinds(keys []key) []keyKind {
	out := make([]keyKind, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.kind)
	}
	return out
}

func TestDecodeSequences(t *testing.T) {
	cases := []struct {
		in   string
		want []keyKind
	}{
		// arrows, CSI and SS3 forms
		{"\x1b[A\x1b[B\x1b[C\x1b[D", []keyKind{keyUp, keyDown, keyRight, keyLeft}},
		{"\x1bOA\x1bOB\x1bOC\x1bOD", []keyKind{keyUp, keyDown, keyRight, keyLeft}},
		// Home and End in every common variant
		{"\x1b[H\x1b[1~\x1b[7~\x1bOH", []keyKind{keyHome, keyHome, keyHome, keyHome}},
		{"\x1b[F\x1b[4~\x1b[8~\x1bOF", []keyKind{keyEnd, keyEnd, keyEnd, keyEnd}},
		{"\x01\x05", []keyKind{keyHome, keyEnd}},
		// Delete, Backspace
		{"\x1b[3~", []keyKind{keyDelete}},
		{"\x7f\x08", []keyKind{keyBackspace, keyBackspace}},
		// word movement: Ctrl/Alt + arrows, Alt-b/f
		{"\x1b[1;5C\x1b[1;5D\x1b[1;3C\x1b[1;3D", []keyKind{keyWordRight, keyWordLeft, keyWordRight, keyWordLeft}},
		{"\x1bb\x1bf\x1bd", []keyKind{keyWordLeft, keyWordRight, keyKillWordForward}},
		{"\x1b[1;2C", []keyKind{keyRight}}, // Shift-→ is a plain move
		// editing and control keys
		{"\x15\x0b\x17\x1b\x7f", []keyKind{keyKillToStart, keyKillToEnd, keyKillWordBack, keyKillWordBack}},
		{"\x03\x04\x0c\r\n\t", []keyKind{keyInterrupt, keyEOF, keyClear, keyEnter, keyNewline, keyTab}},
		{"\x1b\r", []keyKind{keyNewline}}, // Alt-Enter
		{"\x10\x0e\x02\x06", []keyKind{keyUp, keyDown, keyLeft, keyRight}},
		// ignored: F-keys, PgUp, Insert, mouse-ish junk, other control bytes, stray paste end
		{"\x1b[15~\x1b[5~\x1b[2~\x1b[1;2P\x1bOP\x00\x1a\x1b[201~", nil},
		{"\x1bx", nil},
		// two Escapes: the first is a lone Esc
		{"\x1b\x1b[C", []keyKind{keyEsc, keyRight}},
	}
	for _, c := range cases {
		var d decoder
		got := kinds(d.feed([]byte(c.in)))
		if len(got) == 0 {
			got = nil
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("feed(%q) = %v, want %v", c.in, got, c.want)
		}
		if d.pending() {
			t.Errorf("feed(%q) left %q pending", c.in, d.buf)
		}
	}
}

func TestDecodeRunes(t *testing.T) {
	var d decoder
	keys := d.feed([]byte("aก你\xff😀"))
	var runes []rune
	for _, k := range keys {
		if k.kind != keyRune {
			t.Fatalf("unexpected key %v", k)
		}
		runes = append(runes, k.r)
	}
	if string(runes) != "aก你😀" { // the invalid byte is dropped
		t.Errorf("got %q", string(runes))
	}
	// A C1 control character encoded in UTF-8 is not inserted.
	if keys := d.feed([]byte("\u009b")); len(keys) != 0 {
		t.Errorf("C1 control decoded as %v", keys)
	}
}

func TestDecodeSplitInput(t *testing.T) {
	var d decoder
	// An escape sequence and a multi-byte character arriving in pieces.
	pieces := []string{"x\x1b", "[", "1;5", "D", "\xe0\xb8", "\x81", "\x1bO", "F"}
	var got []key
	for _, p := range pieces {
		got = append(got, d.feed([]byte(p))...)
	}
	want := []key{{kind: keyRune, r: 'x'}, {kind: keyWordLeft}, {kind: keyRune, r: 'ก'}, {kind: keyEnd}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestDecodeLoneEscapeAfterPause(t *testing.T) {
	var d decoder
	if keys := d.feed([]byte("a\x1b")); len(keys) != 1 || !d.pending() {
		t.Fatalf("keys %v pending %v", keys, d.pending())
	}
	if got := kinds(d.flush()); !reflect.DeepEqual(got, []keyKind{keyEsc}) {
		t.Errorf("flush = %v", got)
	}
	// ESC [ without a final byte, then a pause: Esc, then "[" as text.
	d.feed([]byte("\x1b["))
	got := d.flush()
	if len(got) != 2 || got[0].kind != keyEsc || got[1].kind != keyRune || got[1].r != '[' {
		t.Errorf("flush = %v", got)
	}
	// A partial UTF-8 character followed by a pause is dropped.
	d.feed([]byte("\xe0\xb8"))
	if got := d.flush(); len(got) != 0 || d.pending() {
		t.Errorf("flush = %v, pending %v", got, d.pending())
	}
}

func TestDecodePaste(t *testing.T) {
	var d decoder
	in := "a\x1b[200~line1\r\nline2\x1b[Ax\x03\x1b[201~b"
	keys := d.feed([]byte(in))
	want := []key{
		{kind: keyRune, r: 'a'},
		{kind: keyPaste, text: "line1\r\nline2\x1b[Ax\x03"},
		{kind: keyRune, r: 'b'},
	}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("got %v, want %v", keys, want)
	}
}

func TestDecodePasteSplitMarkers(t *testing.T) {
	var d decoder
	pieces := []string{"\x1b[20", "0~ab", "c\x1b", "[20", "1", "~\r"}
	var got []key
	for _, p := range pieces {
		got = append(got, d.feed([]byte(p))...)
		if d.pasting && d.pending() {
			t.Fatal("pending must be false inside a paste")
		}
	}
	want := []key{{kind: keyPaste, text: "abc"}, {kind: keyEnter}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestDecodeGarbage(t *testing.T) {
	var d decoder
	// A CSI without a final byte is dropped once it is longer than maxCSI.
	if keys := d.feed([]byte("\x1b[" + strings.Repeat("1", 40))); len(keys) != 0 || d.pending() {
		t.Errorf("got %v, pending %v", keys, d.pending())
	}
	if keys := d.feed([]byte("z")); len(keys) != 1 || keys[0].r != 'z' {
		t.Errorf("got %v", keys)
	}
	// A control byte inside a CSI ends it.
	d = decoder{}
	if got := kinds(d.feed([]byte("\x1b[1\x03"))); !reflect.DeepEqual(got, []keyKind{keyInterrupt}) {
		t.Errorf("got %v", got)
	}
}

func TestPartialSuffix(t *testing.T) {
	cases := map[string]int{"": 0, "abc": 0, "abc\x1b": 1, "x\x1b[20": 4, "\x1b[201": 5, "\x1b[201~": 0}
	for in, want := range cases {
		if got := partialSuffix([]byte(in), pasteEnd); got != want {
			t.Errorf("partialSuffix(%q) = %d, want %d", in, got, want)
		}
	}
}
