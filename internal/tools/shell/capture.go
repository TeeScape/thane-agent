package shell

import (
	"fmt"
	"unicode/utf8"
)

// capture keeps the first headMax and the last tailMax bytes written to it
// and counts everything, so a command can print gigabytes while thane holds
// only a few kilobytes. It is not safe for concurrent use.
type capture struct {
	headMax, tailMax int
	head, tail       []byte
	total            int64
}

func newCapture(headMax, tailMax int) *capture {
	return &capture{headMax: headMax, tailMax: tailMax}
}

// Write never fails.
func (c *capture) Write(p []byte) (int, error) {
	n := len(p)
	c.total += int64(n)
	if room := c.headMax - len(c.head); room > 0 {
		k := min(room, len(p))
		c.head = append(c.head, p[:k]...)
		p = p[k:]
	}
	if len(p) >= c.tailMax {
		// p alone fills the tail: keep only its end.
		c.tail = append(c.tail[:0], p[len(p)-c.tailMax:]...)
		return n, nil
	}
	c.tail = append(c.tail, p...)
	// Trim only when the tail has grown to twice its size, so that
	// appending stays cheap (amortised O(1) per byte).
	if len(c.tail) > 2*c.tailMax {
		c.tail = append(c.tail[:0], c.tail[len(c.tail)-c.tailMax:]...)
	}
	return n, nil
}

// String returns the whole output if it fit, else head + a note on how
// many bytes were left out + tail. Cuts fall on UTF-8 boundaries.
func (c *capture) String() string {
	tail := c.tail
	if len(tail) > c.tailMax {
		tail = tail[len(tail)-c.tailMax:]
	}
	omitted := c.total - int64(len(c.head)) - int64(len(tail))
	if omitted == 0 {
		return string(c.head) + string(tail)
	}
	head := c.head
	// Drop an incomplete character at the end of head ...
	for i := 1; i <= utf8.UTFMax && i <= len(head); i++ {
		if utf8.RuneStart(head[len(head)-i]) {
			if !utf8.FullRune(head[len(head)-i:]) {
				head = head[:len(head)-i]
			}
			break
		}
	}
	// ... and continuation bytes at the start of tail.
	for i := 0; i < utf8.UTFMax && len(tail) > 0 && !utf8.RuneStart(tail[0]); i++ {
		tail = tail[1:]
	}
	omitted = c.total - int64(len(head)) - int64(len(tail))
	return fmt.Sprintf("%s\n… [%d bytes omitted] …\n%s", head, omitted, tail)
}
