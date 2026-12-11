package llm

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadSSE(t *testing.T) {
	in := ": comment\nevent: a\ndata: one\ndata: two\n\ndata: {\"x\":1}\r\n\r\nid: 5\ndata: tail"
	var got []SSEEvent
	if err := ReadSSE(strings.NewReader(in), func(e SSEEvent) error { got = append(got, e); return nil }); err != nil {
		t.Fatal(err)
	}
	want := []SSEEvent{{"a", "one\ntwo"}, {"", `{"x":1}`}, {"", "tail"}}
	if len(got) != len(want) {
		t.Fatalf("got %#v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d: got %#v want %#v", i, got[i], want[i])
		}
	}
}

// endless data: lines with no blank line must not grow memory without bound.
type endlessData struct{ n int }

func (e *endlessData) Read(p []byte) (int, error) {
	if e.n > 40<<20 {
		return 0, io.EOF
	}
	line := "data: " + strings.Repeat("x", 1000) + "\n"
	n := copy(p, line)
	e.n += n
	return n, nil
}

func TestReadSSEEventCap(t *testing.T) {
	err := ReadSSE(&endlessData{}, func(SSEEvent) error { t.Fatal("no event expected"); return nil })
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("want ErrLineTooLong, got %v", err)
	}
}

func TestReadNDJSON(t *testing.T) {
	var lines []string
	err := ReadNDJSON(strings.NewReader("{\"a\":1}\n\n  \n{\"b\":2}"), func(b []byte) error {
		lines = append(lines, string(b))
		return nil
	})
	if err != nil || len(lines) != 2 || lines[1] != `{"b":2}` {
		t.Fatalf("got %v %v", lines, err)
	}
}
