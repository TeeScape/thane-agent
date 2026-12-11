package ui

import (
	"bytes"
	"strings"
	"testing"
)

// renderMD streams chunks through a markdown renderer and ends the response.
func renderMD(color bool, chunks ...string) string {
	var buf bytes.Buffer
	m := markdown{out: &lineOut{w: &buf}, st: styles{on: color}}
	for _, c := range chunks {
		m.Write(c)
	}
	m.Reset()
	return buf.String()
}

const (
	bold  = "\x1b[1m"
	dim   = "\x1b[2m"
	red   = "\x1b[31m"
	green = "\x1b[32m"
	cyan  = "\x1b[36m"
	reset = "\x1b[0m"
)

func TestMarkdownStyles(t *testing.T) {
	in := "# Title\nplain `x` and **b**\n```go\nx := 1\n# not a heading\n  ``\n```\n## Sub\n"
	want := bold + "# Title" + reset + "\n" +
		"plain `x` and **b**\n" +
		dim + "```go" + reset + "\n" +
		cyan + "x := 1" + reset + "\n" +
		cyan + "# not a heading" + reset + "\n" +
		cyan + "  ``" + reset + "\n" +
		dim + "```" + reset + "\n" +
		bold + "## Sub" + reset + "\n"
	if got := renderMD(true, in); got != want {
		t.Fatalf("whole:\n got %q\nwant %q", got, want)
	}
	// Splitting the stream anywhere must not change the result.
	for i := 0; i <= len(in); i++ {
		if got := renderMD(true, in[:i], in[i:]); got != want {
			t.Fatalf("split at %d:\n got %q\nwant %q", i, got, want)
		}
	}
	var chunks []string
	for _, r := range in {
		chunks = append(chunks, string(r))
	}
	if got := renderMD(true, chunks...); got != want {
		t.Fatalf("rune by rune:\n got %q\nwant %q", got, want)
	}
}

func TestMarkdownColorOffIsVerbatim(t *testing.T) {
	in := "# Title\n```\ncode\n```\ntext without newline"
	if got := renderMD(false, in); got != in {
		t.Fatalf("got %q want %q", got, in)
	}
}

func TestMarkdownLineKinds(t *testing.T) {
	cases := []struct{ in, want string }{
		{"#hashtag\n", "#hashtag\n"},
		{"####### seven\n", "####### seven\n"},
		{"    # indented\n", "    # indented\n"},
		{"   # three spaces\n", bold + "   # three spaces" + reset + "\n"},
		{"#\n", bold + "#" + reset + "\n"},
		{"``inline``\n", "``inline``\n"},
		{"\n\n", "\n\n"},
		// A ``` line inside a ~~~ block is code, not a fence.
		{"~~~\n```\n~~~\nafter\n", dim + "~~~" + reset + "\n" + cyan + "```" + reset + "\n" + dim + "~~~" + reset + "\nafter\n"},
		// Empty lines inside a code block are not styled.
		{"```\n\n```\n", dim + "```" + reset + "\n\n" + dim + "```" + reset + "\n"},
	}
	for _, c := range cases {
		if got := renderMD(true, c.in); got != c.want {
			t.Errorf("%q:\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// The renderer holds back at most the undecided start of a line.
func TestMarkdownStreamsWithoutWaitingForNewline(t *testing.T) {
	var buf bytes.Buffer
	m := markdown{out: &lineOut{w: &buf}, st: styles{on: true}}
	step := func(in, want string) {
		t.Helper()
		m.Write(in)
		if got := buf.String(); got != want {
			t.Fatalf("after %q:\n got %q\nwant %q", in, got, want)
		}
	}
	step("Hello wor", "Hello wor")
	step("ld\n##", "Hello world\n")
	step("#", "Hello world\n")
	step(" T", "Hello world\n"+bold+"### T")
	step("itle", "Hello world\n"+bold+"### Title")
	step("\n``", "Hello world\n"+bold+"### Title"+reset+"\n")
	step("`py", "Hello world\n"+bold+"### Title"+reset+"\n"+dim+"```py")
	step("\nx", "Hello world\n"+bold+"### Title"+reset+"\n"+dim+"```py"+reset+"\n"+cyan+"x")
}

func TestMarkdownResetClosesCodeBlock(t *testing.T) {
	var buf bytes.Buffer
	m := markdown{out: &lineOut{w: &buf}, st: styles{on: true}}
	m.Write("```\nunfinished")
	m.Reset()
	if !strings.HasSuffix(buf.String(), cyan+"unfinished"+reset) {
		t.Fatalf("style not closed: %q", buf.String())
	}
	buf.Reset()
	m.Write("next response\n")
	if got := buf.String(); got != "next response\n" {
		t.Fatalf("code state leaked into the next response: %q", got)
	}
}

func TestMarkdownCleansControlCharacters(t *testing.T) {
	cases := []struct {
		chunks []string
		want   string
	}{
		{[]string{"a\x1b[31mred\r\nb\rc\n"}, "a^[[31mred\nb^Mc\n"},
		{[]string{"x\r", "\ny\n"}, "x\ny\n"},                   // CRLF split across chunks
		{[]string{"end\r"}, "end^M"},                           // lone CR at the end
		{[]string{"\x1b]52;c;aGk=\x07\n"}, "^[]52;c;aGk=^G\n"}, // OSC 52 clipboard write
		{[]string{"\u202eevil\u2069\n"}, "<U+202E>evil<U+2069>\n"},
		{[]string{"c1\u009b31m\n"}, "c1<U+009B>31m\n"},
		{[]string{"tab\there ไทย\n"}, "tab\there ไทย\n"},
	}
	for _, c := range cases {
		if got := renderMD(false, c.chunks...); got != c.want {
			t.Errorf("%q: got %q want %q", c.chunks, got, c.want)
		}
	}
}

func TestClean(t *testing.T) {
	if got, want := clean("ok\r\nline\x00\x7f\xff"), "ok\nline^@^?\uFFFD"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestHumanAndClip(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1k", 1234: "1.2k", 200000: "200k", 1500000: "1.5M"} {
		if got := human(n); got != want {
			t.Errorf("human(%d) = %q, want %q", n, got, want)
		}
	}
	if got := clip("ไทยไทย", 3); got != "ไทย…" {
		t.Errorf("clip = %q", got)
	}
	if got := clip("short", 10); got != "short" {
		t.Errorf("clip = %q", got)
	}
}

// countWriter counts Write calls (it has no WriteString on purpose).
type countWriter struct {
	buf    bytes.Buffer
	writes int
}

func (w *countWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.buf.Write(p)
}

// Each streamed piece is written with a single write, not rune by rune.
func TestMarkdownOneWritePerPiece(t *testing.T) {
	var w countWriter
	m := markdown{out: &lineOut{w: &w}, st: styles{on: true}}
	m.Write("# Title\nsome text\n```\ncode")
	if w.writes != 1 {
		t.Fatalf("%d writes for one piece", w.writes)
	}
	m.Write("") // nothing to write
	m.Flush()
	if w.writes != 2 {
		t.Fatalf("%d writes after Flush", w.writes)
	}
}
