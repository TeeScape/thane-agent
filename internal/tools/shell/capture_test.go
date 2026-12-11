package shell

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCaptureSmallOutputIsKeptWhole(t *testing.T) {
	c := newCapture(4, 4)
	for _, s := range []string{"ab", "cd", "ef", "gh"} {
		c.Write([]byte(s))
	}
	if got := c.String(); got != "abcdefgh" {
		t.Errorf("got %q", got)
	}
}

func TestCaptureHeadAndTail(t *testing.T) {
	c := newCapture(5, 5)
	// Many small writes, then one write larger than the whole tail.
	for i := 0; i < 100; i++ {
		c.Write([]byte("0123456789"))
	}
	c.Write([]byte(strings.Repeat("x", 1000) + "TAIL!"))
	got := c.String()
	want := "01234\n… [1995 bytes omitted] …\nTAIL!"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if len(c.tail) > 2*c.tailMax {
		t.Errorf("tail buffer grew to %d", len(c.tail))
	}
}

func TestCaptureCutsOnRuneBoundaries(t *testing.T) {
	c := newCapture(4, 4)
	// "ก" is 3 bytes in UTF-8: the head cut falls inside the second one and
	// the tail cut inside one too.
	c.Write([]byte(strings.Repeat("ก", 10)))
	got := c.String()
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	if !strings.HasPrefix(got, "ก\n… [") || !strings.HasSuffix(got, "] …\nก") {
		t.Errorf("got %q", got)
	}
	if !strings.Contains(got, "[24 bytes omitted]") {
		t.Errorf("omitted count wrong: %q", got)
	}
}
