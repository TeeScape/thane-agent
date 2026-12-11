package llm

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

// SSEEvent is one server-sent event.
type SSEEvent struct {
	Event string // "" when the stream sent no event: field
	Data  string // data: lines joined with "\n"
}

// maxLine bounds a single SSE/NDJSON line (tool arguments can be large).
const maxLine = 16 << 20

// ErrLineTooLong is returned when a stream line, or the data of one SSE
// event, exceeds 16 MiB.
var ErrLineTooLong = errors.New("stream line too long")

// readLine reads one line without its trailing \n or \r\n. It returns
// io.EOF only when no bytes were read.
func readLine(br *bufio.Reader) (string, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := br.ReadLine()
		if err != nil {
			if err == io.EOF && len(buf) > 0 {
				return string(buf), nil
			}
			return "", err
		}
		buf = append(buf, chunk...)
		if len(buf) > maxLine {
			return "", ErrLineTooLong
		}
		if !isPrefix {
			return string(buf), nil
		}
	}
}

// ReadSSE parses a text/event-stream body and calls fn for each event
// (blank-line terminated; a trailing event without a blank line is flushed
// at EOF). Comment lines (":") and id:/retry: fields are ignored. Reading
// stops at the first error from fn, which is returned. A clean EOF returns
// nil.
func ReadSSE(r io.Reader, fn func(SSEEvent) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var ev SSEEvent
	var data []string
	size := 0
	have := false
	flush := func() error {
		if !have {
			return nil
		}
		ev.Data = strings.Join(data, "\n")
		e := ev
		ev, data, size, have = SSEEvent{}, nil, 0, false
		return fn(e)
	}
	for {
		line, err := readLine(br)
		if err == io.EOF {
			return flush()
		}
		if err != nil {
			return err
		}
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			ev.Event = value
			have = true
		case "data":
			size += len(value) + 1
			if size > maxLine {
				return ErrLineTooLong
			}
			data = append(data, value)
			have = true
		}
	}
}

// ReadNDJSON calls fn for each non-blank line of a newline-delimited JSON
// stream (Ollama, claude stream-json). A clean EOF returns nil.
func ReadNDJSON(r io.Reader, fn func(line []byte) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := readLine(br)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		b := bytes.TrimSpace([]byte(line))
		if len(b) == 0 {
			continue
		}
		if err := fn(b); err != nil {
			return err
		}
	}
}
