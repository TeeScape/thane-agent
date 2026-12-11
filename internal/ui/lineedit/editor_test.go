package lineedit

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/core"
)

// script is a source that replays recorded terminal input. An empty chunk
// stands for a pause (the read times out); it is only valid while the
// decoder has a pending key.
type script struct {
	t      *testing.T
	chunks []string
}

func (s *script) read(p []byte, pending bool) (int, error) {
	if len(s.chunks) == 0 {
		return 0, io.EOF
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	if c == "" {
		if !pending {
			s.t.Fatal("script: pause while nothing is pending (the editor would block)")
		}
		return 0, nil
	}
	if len(c) > len(p) {
		s.t.Fatal("script: chunk larger than the read buffer")
	}
	return copy(p, c), nil
}

// run feeds chunks to one editing session on a vt and returns the result.
func run(t *testing.T, hist *history, width int, chunks ...string) (string, error, *vt) {
	t.Helper()
	if hist == nil {
		hist = &history{}
	}
	v := newVT(t, width)
	line, err := edit("> ", hist, &script{t: t, chunks: chunks}, v, func() int { return width })
	return line, err, v
}

func TestEditKeys(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{"plain", []string{"hello\r"}, "hello"},
		{"left and insert", []string{"abc\x1b[DX\r"}, "abXc"},
		{"home variants", []string{"bc\x1b[Ha\x1b[F!\x1b[1~>\x1bOF<\x1b[7~^\x01*\x05$\r"}, "*^>abc!<$"},
		{"end variants", []string{"ab\x01\x1b[4~c\x01\x1b[8~d\x01\x1bOFe\r"}, "abcde"},
		{"delete", []string{"abc\x01\x1b[3~\r"}, "bc"},
		{"backspace", []string{"abc\x7f\x08d\r"}, "ad"},
		{"ctrl-d deletes forward", []string{"abc\x01\x04\r"}, "bc"},
		{"kill keys", []string{"one two three\x17\x17four\x01\x0b\x15five\r"}, "five"},
		{"word keys", []string{"aa bb cc\x1b[1;5D\x1b[1;5DX\x1bfY\r"}, "aa XbbY cc"},
		// สวัสดี: two ← land before the second ส (over the cluster ดี);
		// Backspace then removes only the mark U+0E31.
		{"thai typing", []string{"ส", "วัสดี", "\x1b[D\x1b[D\x7f\r"}, "สวสดี"},
		{"split escape sequence", []string{"ab", "\x1b", "[", "D", "X\r"}, "aXb"},
		{"lone escape then text", []string{"ab", "\x1b", "", "c\r"}, "abc"},
		{"paste keeps newlines", []string{"\x1b[200~line1\r\nline2\rline3\x1b[201~\r"}, "line1\nline2\nline3"},
		{"paste drops control chars", []string{"\x1b[200~a\x1b[31mb\x07c\x1b[201~\r"}, "a[31mbc"},
		{"paste split across reads", []string{"\x1b[20", "0~ab", "c\x1b[2", "01~", "\r"}, "abc"},
		{"backslash continues", []string{"one \\\rtwo\r"}, "one \ntwo"},
		{"ctrl-j inserts newline", []string{"a\nb\r"}, "a\nb"},
		{"alt-enter inserts newline", []string{"a\x1b\rb\r"}, "a\nb"},
		{"tab", []string{"a\tb\r"}, "a\tb"},
		{"unknown keys ignored", []string{"a\x1b[15~\x1b[5~\x00\x1abc\r"}, "abc"},
		{"invalid utf-8 ignored", []string{"a\xffb\r"}, "ab"},
		{"multi-line up/down", []string{"abc\nde\x1b[AX\x1b[BY\r"}, "abXc\ndeY"},
		{"ctrl-l", []string{"ab\x0cc\r"}, "abc"},
	}
	for _, c := range cases {
		line, err, _ := run(t, nil, 40, c.chunks...)
		if err != nil || line != c.want {
			t.Errorf("%s: got (%q, %v), want %q", c.name, line, err, c.want)
		}
	}
}

func TestEditInterruptAndEOF(t *testing.T) {
	line, err, v := run(t, nil, 40, "abc\x03")
	if !errors.Is(err, core.ErrInterrupt) || line != "" {
		t.Errorf("Ctrl-C: (%q, %v)", line, err)
	}
	if got := v.screen(); len(got) != 1 || got[0] != "> abc^C" || v.cursor() != (point{1, 0}) {
		t.Errorf("Ctrl-C screen %q cursor %v", got, v.cursor())
	}

	line, err, _ = run(t, nil, 40, "\x04")
	if err != io.EOF || line != "" {
		t.Errorf("Ctrl-D: (%q, %v)", line, err)
	}

	// Input ending (terminal hang-up) is an error, not a submitted line.
	if _, err, _ := run(t, nil, 40, "abc"); err != io.EOF {
		t.Errorf("hang-up: %v", err)
	}
}

func TestEditHistory(t *testing.T) {
	h := &history{entries: []string{"first", "second\nline"}}
	cases := []struct {
		chunks []string
		want   string
	}{
		{[]string{"\x1b[A\r"}, "second\nline"},
		// From the end of a multi-line entry, ↑ first moves within it.
		{[]string{"\x1b[A\x1b[A\x1b[A\r"}, "first"},
		{[]string{"\x10\x10\x10\x10\r"}, "first"}, // stops at the oldest
		{[]string{"draft\x1b[A\x1b[B\r"}, "draft"},
		{[]string{"draft\x1b[A\x1b[A\x1b[A\x1b[B\x1b[B\x1b[B\r"}, "draft"},
		{[]string{"\x1b[B\r"}, ""},
	}
	for _, c := range cases {
		line, err, _ := run(t, h, 40, c.chunks...)
		if err != nil || line != c.want {
			t.Errorf("%q: got (%q, %v), want %q", c.chunks, line, err, c.want)
		}
	}
}

func TestEditScreen(t *testing.T) {
	// Type past the margin, go back into the first row, delete, submit.
	line, err, v := run(t, nil, 12, "abcdefghijklmnop", "\x1b[H\x1b[3~", "\x1b[F\r")
	if err != nil || line != "bcdefghijklmnop" {
		t.Fatalf("got (%q, %v)", line, err)
	}
	want := []string{"> bcdefghijk", "lmnop"}
	if got := v.screen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("screen %q, want %q", got, want)
	}
	if v.cursor() != (point{2, 0}) {
		t.Errorf("cursor after submit %v", v.cursor())
	}

	// Thai and CJK text: the screen shows exactly what was typed.
	_, _, v = run(t, nil, 40, "สวัสดี ภาษาไทย 中文\r")
	if got := v.screen(); len(got) != 1 || got[0] != "> สวัสดี ภาษาไทย 中文" {
		t.Errorf("screen %q", got)
	}

	// A paste that shrinks back to one line leaves no stale rows behind.
	_, _, v = run(t, nil, 20, "\x1b[200~1\n2\n3\n4\x1b[201~", "\x15\x7f\x15\x7f\x15\x7f\x15", "ok\r")
	if got := v.screen(); len(got) != 1 || got[0] != "> ok" {
		t.Errorf("screen %q", got)
	}

	// Bracketed paste is switched on for the session and off at the end.
	var out strings.Builder
	edit("> ", &history{}, &script{t: t, chunks: []string{"x\r"}}, &out, func() int { return 40 })
	if s := out.String(); !strings.HasPrefix(s, pasteOn) || !strings.HasSuffix(s, pasteOff) {
		t.Errorf("paste mode not toggled: %q", s)
	}
}

func TestSessionContinuationOnlyAtEnd(t *testing.T) {
	s := &session{hist: &history{}}
	s.buf.set(`a\b`)
	if s.handle(key{kind: keyEnter}) != actSubmit {
		t.Error("a backslash in the middle must not continue the line")
	}
}

func TestCleanPaste(t *testing.T) {
	got := string(cleanPaste("a\r\nb\rc\x1b[0m\x00\td\u0085e"))
	if got != "a\nb\nc[0m\tde" {
		t.Errorf("got %q", got)
	}
}

func TestPlainMode(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	outPath := filepath.Join(t.TempDir(), "out")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	e, err := New(r, out, "")
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.tty {
		t.Fatal("a pipe was taken for a terminal")
	}
	go func() {
		w.WriteString("first\r\nsec\\\nond\nlast")
		w.Close()
	}()
	for _, want := range []string{"first", "sec\nond", "last"} {
		line, err := e.ReadLine("> ")
		if err != nil || line != want {
			t.Fatalf("got (%q, %v), want %q", line, err, want)
		}
	}
	if _, err := e.ReadLine("> "); err != io.EOF {
		t.Errorf("at end: %v", err)
	}
	if b, _ := os.ReadFile(outPath); string(b) != "> > > > " {
		t.Errorf("prompts written: %q", b)
	}
	e.Close()
	if _, err := e.ReadLine("> "); err != io.EOF {
		t.Errorf("after Close: %v", err)
	}
}

func TestPlainModeContinuationAtEOF(t *testing.T) {
	r, w, _ := os.Pipe()
	defer r.Close()
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	e, err := New(r, devnull, "")
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString("dangling \\\n")
	w.Close()
	if line, err := e.ReadLine(""); err != nil || line != "dangling " {
		t.Errorf("got (%q, %v)", line, err)
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New(nil, os.Stdout, ""); err == nil {
		t.Error("nil input accepted")
	}
	if _, err := New(os.Stdin, os.Stdout, t.TempDir()); err == nil {
		t.Error("unreadable history accepted")
	}
}

func TestIsTerminal(t *testing.T) {
	r, w, _ := os.Pipe()
	defer r.Close()
	defer w.Close()
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	if IsTerminal(r) || IsTerminal(devnull) || IsTerminal(nil) {
		t.Error("pipe, /dev/null or nil reported as a terminal")
	}
}
