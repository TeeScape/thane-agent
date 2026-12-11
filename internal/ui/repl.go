package ui

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
)

// repl is the state of one interactive session.
type repl struct {
	o      Options
	eng    core.Engine
	st     styles
	pr     *printer
	reader core.LineReader
	intr   interrupter
	hinted bool // the "how to quit" hint was shown
}

// RunREPL runs the interactive loop until /exit, end of input (Ctrl-D) or
// a read error. Ctrl-C while a request runs cancels that request only; at
// the prompt the line reader handles it (clears the line). Errors from the
// engine are printed and the loop goes on.
func RunREPL(ctx context.Context, o Options) error {
	o = withDefaults(o)
	if o.Engine == nil {
		return errors.New("ui: no engine")
	}
	r := &repl{
		o:      o,
		eng:    o.Engine,
		st:     styles{on: colorEnabled(o)},
		pr:     newPrinter(o, false),
		reader: readerFor(o),
	}
	stop := r.intr.listen(o.Interrupts)
	defer stop()

	r.banner()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := r.reader.ReadLine(r.prompt())
		r.pr.ans.mid = false // the user's Enter ended the prompt line
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			r.pr.ans.write("\n")
			return nil
		case errors.Is(err, core.ErrInterrupt):
			if !r.hinted {
				r.say(r.st.dim("(Ctrl-D or /exit to quit)"))
				r.hinted = true
			}
			continue
		case errors.Is(err, errLineTooLong):
			r.fail(err.Error())
			continue
		default:
			return err
		}
		switch {
		case strings.TrimSpace(line) == "":
		case strings.HasPrefix(line, "/"):
			if quit := r.command(ctx, line); quit {
				return nil
			}
		default:
			r.send(ctx, strings.TrimSpace(line))
		}
	}
}

// send runs one request and reports how it ended.
func (r *repl) send(ctx context.Context, input string) {
	before := r.eng.Stats()
	err := r.intr.run(ctx, func(ctx context.Context) error {
		return r.eng.Run(ctx, input, r.pr)
	})
	r.pr.finish()
	r.report(ctx, err)
	r.pr.status(before, r.eng.Stats())
}

// report prints how a run (or compaction) ended when it did not succeed.
func (r *repl) report(ctx context.Context, err error) {
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled) && ctx.Err() == nil:
		r.say(r.st.dim("cancelled"))
	case r.o.StepLimit != nil && errors.Is(err, r.o.StepLimit):
		// Not a failure: the history is consistent and the next message
		// lets the agent go on.
		r.say(r.st.dim("stopped after the step limit; send a message to continue"))
	default:
		r.fail("error: " + err.Error())
	}
}

// say prints s (already cleaned and styled) on a line of its own.
func (r *repl) say(s string) { r.pr.ans.line(s) }

// maxErrorRunes bounds a printed error (a proxy may answer with a page of HTML).
const maxErrorRunes = 2000

// fail prints an error message in red.
func (r *repl) fail(msg string) {
	msg = clip(strings.TrimRight(clean(msg), "\n"), maxErrorRunes)
	for _, l := range strings.Split(msg, "\n") {
		r.say(r.st.red(l))
	}
}

// banner prints "thane <ver> · <provider>/<model> · mode <m> · <workspace>".
func (r *repl) banner() {
	ver := r.o.Version
	if ver == "" {
		ver = "dev"
	}
	parts := []string{
		r.st.bold("thane") + " " + clean(ver),
		providerLabel(r.eng.Provider()),
		"mode " + clean(string(r.eng.Mode())),
	}
	if r.o.Workspace != "" {
		parts = append(parts, clean(shortPath(r.o.Workspace)))
	}
	r.say(strings.Join(parts, " · "))
}

// prompt is "> ", prefixed with the mode when it is not the default, as a
// reminder that tools may run without asking.
func (r *repl) prompt() string {
	if m := r.eng.Mode(); m != core.ModeAsk && m != "" {
		return clean(string(m)) + " > "
	}
	return "> "
}

// providerLabel is "<name>/<model>" for display.
func providerLabel(p llm.Provider) string {
	if p == nil {
		return "(no provider)"
	}
	model := p.Model()
	if model == "" {
		model = "(default model)"
	}
	return clean(p.Name()) + "/" + clean(model)
}

// shortPath shows the home directory as "~".
func shortPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return p
}

// RunOnce answers prompt and returns (-p mode). The text of the final
// response goes to o.Out as plain text once it is complete; tool activity,
// text written before tool calls, notes and the token line go to o.Err.
// Ctrl-C cancels the run. The engine's error is returned, not printed.
func RunOnce(ctx context.Context, o Options, prompt string) error {
	o = withDefaults(o)
	if o.Engine == nil {
		return errors.New("ui: no engine")
	}
	if strings.TrimSpace(prompt) == "" {
		return errors.New("empty prompt")
	}
	pr := newPrinter(o, true)
	var intr interrupter
	stop := intr.listen(o.Interrupts)
	defer stop()

	before := o.Engine.Stats()
	err := intr.run(ctx, func(ctx context.Context) error {
		return o.Engine.Run(ctx, prompt, pr)
	})
	pr.finish()
	pr.status(before, o.Engine.Stats())
	return err
}

// interrupter routes Ctrl-C (SIGINT) to the request that is running: it
// cancels that request's context only, never the parent. When nothing runs
// the signal is ignored, so Ctrl-C never kills thane (the line editor turns
// Ctrl-C at the prompt into core.ErrInterrupt itself).
type interrupter struct {
	mu     sync.Mutex
	cancel context.CancelFunc // of the running request; nil at the prompt
}

// listen forwards signals from src (nil = os/signal SIGINT) until the
// returned stop function is called.
func (i *interrupter) listen(src func() (<-chan os.Signal, func())) (stop func()) {
	if src == nil {
		src = osInterrupts
	}
	sigs, stopSigs := src()
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case _, ok := <-sigs:
				if !ok {
					return
				}
				i.fire()
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-finished
		if stopSigs != nil {
			stopSigs()
		}
	}
}

func (i *interrupter) fire() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cancel != nil {
		i.cancel()
	}
}

func (i *interrupter) set(cancel context.CancelFunc) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.cancel = cancel
}

// run calls f with a context that Ctrl-C cancels. The cancel function also
// travels in the context (see cancelRun) for the approval prompt.
func (i *interrupter) run(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	i.set(cancel)
	defer i.set(nil)
	return f(withRunCancel(ctx, cancel))
}

// osInterrupts delivers SIGINT. While it is registered the default action
// (terminating thane) is disabled; Ctrl-\ (SIGQUIT) still ends thane, through
// cmd/thane's clean shutdown (running commands are stopped, the terminal is
// restored).
func osInterrupts() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	return ch, func() { signal.Stop(ch) }
}

// maxLineBytes bounds one line read by plainReader.
const maxLineBytes = 1 << 20

var errLineTooLong = errors.New("input line too long (over 1 MiB); it was discarded")

// plainReader reads lines from a stream that is not handled by the line
// editor. It reads one byte at a time and never past the newline, so the
// REPL and the approval prompt can each have their own plainReader on the
// same input without one buffering data the other needs.
type plainReader struct {
	in     io.Reader
	out    io.Writer
	prompt bool // write prompts: only when in is a terminal
}

func newPlainReader(in io.Reader, out io.Writer) *plainReader {
	return &plainReader{in: in, out: out, prompt: isTerminal(in)}
}

// isTerminal reports whether r is a character device (a terminal).
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// ReadLine implements core.LineReader. A last line without a newline is
// returned before io.EOF; a trailing "\r" is dropped.
func (p *plainReader) ReadLine(prompt string) (string, error) {
	if p.prompt {
		io.WriteString(p.out, prompt)
	}
	var buf []byte
	var b [1]byte
	tooLong := false
	for {
		n, err := p.in.Read(b[:])
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			if len(buf) < maxLineBytes {
				buf = append(buf, b[0])
			} else {
				tooLong = true // keep reading to the newline, dropping bytes
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && (len(buf) > 0 || tooLong) {
				break
			}
			return "", err
		}
	}
	if tooLong {
		return "", errLineTooLong
	}
	return strings.TrimSuffix(string(buf), "\r"), nil
}
