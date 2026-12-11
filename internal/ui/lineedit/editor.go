// Package lineedit is the line editor behind thane's prompt: raw terminal
// mode through ioctl (no third-party code), UTF-8 editing that understands
// wide (CJK) characters and Thai combining marks, persistent history,
// bracketed paste and multi-line input.
//
// The editing logic (buffer.go, keys.go, render.go, the session below)
// does no I/O of its own, so it is tested without a terminal; only
// Editor.ReadLine touches the terminal, and it restores the terminal's
// state before it returns, including when it panics.
package lineedit

import (
	"bufio"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/TeeScape/thane-agent/internal/core"
)

// Editor reads lines with editing and history. When in and out are not
// both terminals it reads plain lines instead. ReadLine must not be called
// concurrently.
type Editor struct {
	in, out *os.File
	inFd    int
	outFd   int
	tty     bool          // both in and out are terminals: edit in raw mode
	plain   *bufio.Reader // line reader for the non-terminal case
	hist    *history

	mu     sync.Mutex
	saved  *termState // the terminal's state before raw mode; nil when not in raw mode
	closed bool
}

var _ core.LineReader = (*Editor)(nil)

// IsTerminal reports whether f is a terminal. (Like os.File.Fd, it puts f
// into blocking mode.)
func IsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := getState(int(f.Fd()))
	return err == nil
}

// New returns an editor reading from in and drawing on out. historyPath
// is where history is kept ("" = keep it only in memory). New fails only
// when an existing history file cannot be read. Like IsTerminal, it puts in
// and out into blocking mode.
func New(in, out *os.File, historyPath string) (*Editor, error) {
	if in == nil || out == nil {
		return nil, errors.New("lineedit: nil input or output")
	}
	h, err := loadHistory(historyPath)
	if err != nil {
		return nil, err
	}
	e := &Editor{in: in, out: out, inFd: int(in.Fd()), outFd: int(out.Fd()), hist: h}
	e.tty = IsTerminal(in) && IsTerminal(out)
	if !e.tty {
		e.plain = bufio.NewReader(in)
	}
	return e, nil
}

// ReadLine shows prompt and returns the line the user entered, which may
// contain newlines (pastes, continuation lines). It returns
// core.ErrInterrupt on Ctrl-C and io.EOF on Ctrl-D at an empty line. The
// terminal is in raw mode only while ReadLine runs, so Ctrl-C still sends
// SIGINT while thane is busy. The prompt may contain colour escape
// sequences; it should start at the beginning of a line.
func (e *Editor) ReadLine(prompt string) (string, error) {
	return e.readLine(prompt, true)
}

// ReadLineNoHistory is ReadLine for answers that do not belong in the
// input history, such as thane's approval prompt: the line is not recorded,
// and ↑ recalls nothing, so an earlier message cannot be submitted as an
// answer by accident.
func (e *Editor) ReadLineNoHistory(prompt string) (string, error) {
	return e.readLine(prompt, false)
}

func (e *Editor) readLine(prompt string, useHistory bool) (string, error) {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return "", io.EOF
	}
	if !e.tty {
		return e.readPlain(prompt) // plain reading never uses history
	}
	src, err := e.enterRaw()
	if err != nil {
		return "", err
	}
	defer e.restore() // runs on every return and on panic
	return editLine(prompt, e.hist, useHistory, src, e.out, e.width)
}

// editLine runs edit with the editor's history and records the submitted
// line, or, without useHistory, with an empty throwaway history.
func editLine(prompt string, h *history, useHistory bool, src source, w io.Writer, width func() int) (string, error) {
	if !useHistory {
		return edit(prompt, &history{}, src, w, width)
	}
	line, err := edit(prompt, h, src, w, width)
	if err == nil {
		h.add(line)
	}
	return line, err
}

// Close restores the terminal if it is still in raw mode. Later ReadLine
// calls return io.EOF.
//
// Close may run while ReadLine is still blocked reading (thane's SIGTERM
// handler calls it, then exits without ReadLine returning). In that case
// it also switches bracketed paste off and ends the line, which ReadLine
// would otherwise do on its way out: a terminal left in bracketed-paste
// mode wraps every later paste in ESC[200~ ... ESC[201~ for programs that
// do not manage the mode themselves.
func (e *Editor) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	if e.tty && e.saved != nil {
		// Still raw (no output processing), hence "\r\n".
		_, _ = io.WriteString(e.out, pasteOff+"\r\n")
	}
	return e.restoreLocked()
}

func (e *Editor) enterRaw() (*ttySource, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Checked again under the lock: Close (thane's SIGTERM handler) may have
	// run since readLine looked. Entering raw mode after it would leave the
	// terminal raw, with bracketed paste on, when thane exits without this
	// ReadLine returning.
	if e.closed {
		return nil, io.EOF
	}
	old, err := getState(e.inFd)
	if err != nil {
		return nil, err
	}
	raw := rawState(old)
	if err := setState(e.inFd, raw); err != nil {
		return nil, err
	}
	e.saved = old
	return &ttySource{fd: e.inFd, raw: raw, timed: withTimeout(raw)}, nil
}

func (e *Editor) restore() {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.restoreLocked()
}

func (e *Editor) restoreLocked() error {
	if e.saved == nil {
		return nil
	}
	err := setState(e.inFd, e.saved)
	e.saved = nil
	return err
}

func (e *Editor) width() int {
	if w := termWidth(e.outFd); w > 0 {
		return w
	}
	return 80
}

// readPlain reads a line without editing (input is a pipe or file). A line
// ending in a backslash continues on the next one, as in the editor.
func (e *Editor) readPlain(prompt string) (string, error) {
	if prompt != "" {
		if _, err := io.WriteString(e.out, prompt); err != nil {
			return "", err
		}
	}
	var lines []string
	for {
		line, err := e.plain.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			if err == io.EOF && len(lines) > 0 {
				return strings.Join(lines, "\n"), nil // input ended after a continuation
			}
			return "", err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if err == nil && strings.HasSuffix(line, `\`) {
			lines = append(lines, strings.TrimSuffix(line, `\`))
			continue
		}
		return strings.Join(append(lines, line), "\n"), nil
	}
}

// source delivers terminal input. When pending is true the decoder holds
// an incomplete key; read must then return (0, nil) if nothing arrives
// shortly, so that a lone Esc is not taken for the start of a sequence.
type source interface {
	read(p []byte, pending bool) (int, error)
}

// ttySource reads from a terminal in raw mode.
type ttySource struct {
	fd    int
	raw   *termState // blocking reads
	timed *termState // reads give up after 100 ms
}

func (t *ttySource) read(p []byte, pending bool) (int, error) {
	if pending {
		if err := setState(t.fd, t.timed); err != nil {
			return 0, err
		}
		defer setState(t.fd, t.raw)
	}
	n, err := readFD(t.fd, p)
	if err != nil {
		return 0, err
	}
	if n == 0 && !pending {
		return 0, io.EOF // the terminal hung up
	}
	return n, nil
}

// edit runs one editing session on a terminal already in raw mode: it
// draws the prompt, applies keys until the line is submitted or abandoned,
// and returns the line.
func edit(prompt string, hist *history, src source, w io.Writer, width func() int) (string, error) {
	s := &session{hist: hist, histPos: len(hist.entries)}
	var dec decoder
	var r renderer
	write := func(str string) error {
		_, err := io.WriteString(w, str)
		return err
	}
	if err := write(pasteOn + r.draw(prompt, s.buf.text, s.buf.pos, width())); err != nil {
		return "", err
	}
	defer write(pasteOff)

	in := make([]byte, 4096)
	for {
		n, err := src.read(in, dec.pending())
		if err != nil {
			return "", err
		}
		var keys []key
		if n == 0 {
			keys = dec.flush()
		} else {
			keys = dec.feed(in[:n])
		}
		redraw := false
		for _, k := range keys {
			switch s.handle(k) {
			case actRedraw:
				redraw = true
			case actClear:
				if err := write(clearScreen); err != nil {
					return "", err
				}
				r.cursorRow = 0
				redraw = true
			case actSubmit:
				return s.buf.String(), write(r.finish(prompt, s.buf.text, width(), ""))
			case actInterrupt:
				if err := write(r.finish(prompt, s.buf.text, width(), "^C")); err != nil {
					return "", err
				}
				return "", core.ErrInterrupt
			case actEOF:
				if err := write(r.finish(prompt, s.buf.text, width(), "")); err != nil {
					return "", err
				}
				return "", io.EOF
			}
		}
		if redraw {
			if err := write(r.draw(prompt, s.buf.text, s.buf.pos, width())); err != nil {
				return "", err
			}
		}
	}
}

type action int

const (
	actNone      action = iota // nothing changed
	actRedraw                  // the buffer or cursor changed
	actClear                   // clear the screen and redraw
	actSubmit                  // return the line
	actInterrupt               // Ctrl-C
	actEOF                     // Ctrl-D on an empty line
)

// session is the state of one ReadLine call: the buffer and the position
// in history.
type session struct {
	buf     buffer
	hist    *history
	histPos int    // index of the history entry shown; len(entries) = the new line
	draft   string // the new line, kept while browsing history
}

func (s *session) handle(k key) action {
	b := &s.buf
	switch k.kind {
	case keyRune:
		b.insert(k.r)
	case keyPaste:
		b.insert(cleanPaste(k.text)...)
	case keyTab:
		b.insert('\t')
	case keyNewline:
		b.insert('\n')
	case keyEnter:
		if n := len(b.text); n > 0 && b.text[n-1] == '\\' {
			// A line ending in a backslash continues on the next line.
			b.text[n-1] = '\n'
			b.pos = n
			return actRedraw
		}
		return actSubmit
	case keyBackspace:
		b.backspace()
	case keyDelete:
		b.delete()
	case keyEOF:
		if len(b.text) == 0 {
			return actEOF
		}
		b.delete()
	case keyLeft:
		b.left()
	case keyRight:
		b.right()
	case keyHome:
		b.home()
	case keyEnd:
		b.end()
	case keyWordLeft:
		b.wordLeft()
	case keyWordRight:
		b.wordRight()
	case keyKillToStart:
		b.killToStart()
	case keyKillToEnd:
		b.killToEnd()
	case keyKillWordBack:
		b.killWordBack()
	case keyKillWordForward:
		b.killWordForward()
	case keyUp:
		if !b.up() {
			s.historyPrev()
		}
	case keyDown:
		if !b.down() {
			s.historyNext()
		}
	case keyInterrupt:
		return actInterrupt
	case keyClear:
		return actClear
	default: // keyNone, keyEsc
		return actNone
	}
	return actRedraw
}

func (s *session) historyPrev() {
	if s.histPos == 0 {
		return
	}
	if s.histPos == len(s.hist.entries) {
		s.draft = s.buf.String()
	}
	s.histPos--
	s.buf.set(s.hist.entries[s.histPos])
}

func (s *session) historyNext() {
	if s.histPos >= len(s.hist.entries) {
		return
	}
	s.histPos++
	if s.histPos == len(s.hist.entries) {
		s.buf.set(s.draft)
		return
	}
	s.buf.set(s.hist.entries[s.histPos])
}

// cleanPaste normalises pasted text: CRLF and CR become LF, and control
// characters other than tab and newline are dropped (a paste must not be
// able to smuggle in escape sequences).
func cleanPaste(text string) []rune {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	out := make([]rune, 0, len(text))
	for _, r := range text {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0)) {
			out = append(out, r)
		}
	}
	return out
}
