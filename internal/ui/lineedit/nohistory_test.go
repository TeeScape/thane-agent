package lineedit

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Answers read without history (thane's approval prompt) are neither
// recorded nor able to recall earlier entries; ordinary lines still are.
func TestEditLineNoHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	h, err := loadHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	h.add("fix the test")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(useHistory bool, chunks ...string) string {
		t.Helper()
		var out strings.Builder
		line, err := editLine("> ", h, useHistory, &script{t: t, chunks: chunks}, &out, func() int { return 40 })
		if err != nil {
			t.Fatal(err)
		}
		return line
	}

	// ↑ recalls nothing, and the answers are not recorded.
	if got := edit(false, "\x1b[A\r"); got != "" {
		t.Errorf("↑ at a no-history prompt recalled %q", got)
	}
	for _, answer := range []string{"y", "a", "use make test instead"} {
		if got := edit(false, answer+"\r"); got != answer {
			t.Errorf("got %q want %q", got, answer)
		}
	}
	if !reflect.DeepEqual(h.entries, []string{"fix the test"}) {
		t.Errorf("history entries %q", h.entries)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("history file changed: %q", after)
	}

	// The REPL prompt still records and recalls.
	if got := edit(true, "\x1b[A\r"); got != "fix the test" {
		t.Errorf("↑ recalled %q", got)
	}
	edit(true, "next message\r")
	if !reflect.DeepEqual(h.entries, []string{"fix the test", "next message"}) {
		t.Errorf("history entries %q", h.entries)
	}
}

// ReadLineNoHistory also works on plain (non-terminal) input.
func TestReadLineNoHistoryPlain(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	path := filepath.Join(t.TempDir(), "history")
	e, err := New(r, devnull, path)
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString("y\n")
	w.Close()
	if line, err := e.ReadLineNoHistory("> "); err != nil || line != "y" {
		t.Fatalf("got (%q, %v)", line, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("history file written: %v", err)
	}
}

// Close while ReadLine is blocked in raw mode (thane's SIGTERM handler)
// switches bracketed paste off, since ReadLine never gets to; otherwise it
// writes nothing.
func TestCloseTurnsBracketedPasteOff(t *testing.T) {
	newEditor := func(tty, raw bool) (*Editor, *os.File) {
		t.Helper()
		// in is a pipe, so restoring its "terminal state" fails harmlessly
		// and the test never touches a real terminal.
		in, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { in.Close(); inW.Close() })
		outR, out, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { outR.Close() })
		e := &Editor{in: in, out: out, inFd: int(in.Fd()), outFd: int(out.Fd()), tty: tty, hist: &history{}}
		if raw {
			e.saved = &termState{}
		}
		return e, outR
	}
	readAll := func(e *Editor, r *os.File) string {
		t.Helper()
		e.Close()
		e.out.Close()
		b := make([]byte, 64)
		n, _ := r.Read(b)
		return string(b[:max(n, 0)])
	}

	e, r := newEditor(true, true)
	if got := readAll(e, r); got != pasteOff+"\r\n" {
		t.Errorf("Close in raw mode wrote %q, want %q", got, pasteOff+"\r\n")
	}
	if e.saved != nil {
		t.Error("saved state not cleared")
	}
	for _, c := range []struct{ tty, raw bool }{{true, false}, {false, false}} {
		e, r := newEditor(c.tty, c.raw)
		if got := readAll(e, r); got != "" {
			t.Errorf("tty=%v raw=%v: Close wrote %q", c.tty, c.raw, got)
		}
	}
}

// Close that runs after ReadLine checked for it but before raw mode starts
// must win: enterRaw re-checks under the lock, so the terminal is never put
// into raw mode (and bracketed paste) after thane's SIGTERM handler restored it.
func TestEnterRawAfterClose(t *testing.T) {
	in, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer inW.Close()
	e := &Editor{in: in, out: inW, inFd: int(in.Fd()), outFd: int(inW.Fd()), tty: true, hist: &history{}}
	e.Close()
	if src, err := e.enterRaw(); err != io.EOF || src != nil || e.saved != nil {
		t.Fatalf("enterRaw after Close: %v, %v (saved %v)", src, err, e.saved != nil)
	}
}
