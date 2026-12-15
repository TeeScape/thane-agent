// Command thane is a terminal coding agent. It talks to the model backend the
// user picks (OpenAI or a compatible server, Anthropic, Gemini, Ollama, or
// the logged-in Claude Code CLI) and lets the model read, edit and run code
// in the current directory, with every side effect going through thane's own
// permission gate.
//
// This file wires the packages together: flags, configuration, provider,
// workspace, tools, session store, line editor, and the REPL or one-shot
// mode. Subcommands (init, doctor, version) live in subcommands.go and the
// provider factory in providers.go.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/TeeScape/thane-agent/internal/jobs"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/TeeScape/thane-agent/internal/agent"
	"github.com/TeeScape/thane-agent/internal/config"
	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/session"
	"github.com/TeeScape/thane-agent/internal/tools"
	"github.com/TeeScape/thane-agent/internal/tools/fstools"
	"github.com/TeeScape/thane-agent/internal/tools/shell"
	"github.com/TeeScape/thane-agent/internal/ui"
	"github.com/TeeScape/thane-agent/internal/ui/lineedit"
)

// version is printed by `thane version` and in the REPL banner.
const version = "0.3.0"

// Exit codes. A terminating signal (SIGTERM, SIGHUP, SIGQUIT) exits with
// 128 + its number.
const (
	exitOK        = 0
	exitError     = 1
	exitStepLimit = 3   // -p: the step limit stopped the task before it was done
	exitInterrupt = 130 // 128 + SIGINT, as shells report it
)

// maxStdinPrompt bounds a -p prompt read from standard input.
const maxStdinPrompt = 10 << 20

func main() {
	os.Exit(run(os.Args[1:]))
}

// options are the parsed command-line flags.
type options struct {
	print    bool
	provider string
	model    string
	mode     string
	cont     bool
	resume   string
	addDirs  stringList
	config   string
	noColor  bool
	maxSteps int
	noSess   bool
	version  bool
	prompt   []string // positional arguments
}

// stringList is a repeatable string flag (-add-dir a -add-dir b).
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

const usageText = `thane - a terminal coding agent

Usage:
  thane [flags] [prompt]      start the interactive session (prompt = first message)
  thane -p [flags] [prompt]   answer once and exit (prompt from args, or stdin)
  thane init                  write a default config file to edit
  thane doctor                check config, API keys and endpoints (never prints keys)
  thane jobs init|list|run    unattended read-only jobs that write reports (thane jobs -h)
  thane version               print the version

Flags:
`

// newFlagSet declares thane's flags on a fresh FlagSet bound to o.
func newFlagSet(o *options, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("thane", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&o.print, "p", false, "print mode: answer the prompt once and exit")
	fs.StringVar(&o.provider, "provider", "", "provider name from the config (default: config default_provider or the first usable)")
	fs.StringVar(&o.model, "model", "", "model id for the provider (default: the provider's configured model)")
	fs.StringVar(&o.mode, "mode", "", "permission mode: readonly, ask, auto-edit or yolo (default: config mode)")
	fs.BoolVar(&o.cont, "c", false, "continue the latest session of this workspace")
	fs.StringVar(&o.resume, "resume", "", "resume the session with this id (or unique id prefix)")
	fs.Var(&o.addDirs, "add-dir", "allow file tools in this extra directory (repeatable)")
	fs.StringVar(&o.config, "config", "", "config file (default: $THANE_CONFIG or ~/.config/thane/config.json)")
	fs.BoolVar(&o.noColor, "no-color", false, "disable colour output")
	fs.IntVar(&o.maxSteps, "max-steps", 0, "model calls per request (default: config max_steps)")
	fs.BoolVar(&o.noSess, "no-session", false, "do not save this run as a session (thane -c will not see it)")
	fs.BoolVar(&o.version, "version", false, "print the version and exit")
	fs.Usage = func() {
		fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
	}
	return fs
}

// parseArgs parses flags anywhere on the command line (`thane "fix it" -mode
// yolo` works too); everything after "--" is prompt text.
func parseArgs(args []string, stderr io.Writer) (*options, error) {
	o := &options{}
	fs := newFlagSet(o, stderr)
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		left := fs.Args()
		if len(left) == 0 {
			break
		}
		// Parse stops at the first non-flag or right after "--".
		if consumed := len(rest) - len(left); consumed > 0 && rest[consumed-1] == "--" {
			o.prompt = append(o.prompt, left...)
			break
		}
		o.prompt = append(o.prompt, left[0])
		rest = left[1:]
	}
	return o, nil
}

// run is main without os.Exit, so deferred clean-ups run.
func run(args []string) int {
	stdout, stderr := os.Stdout, os.Stderr

	// Subcommands are recognised only as the first argument.
	if len(args) > 0 {
		switch args[0] {
		case "version":
			fmt.Fprintln(stdout, "thane "+version)
			return exitOK
		case "init":
			return cmdInit(args[1:], stdout, stderr)
		case "doctor":
			return cmdDoctor(args[1:], stdout, stderr)
		case "jobs":
			return cmdJobs(args[1:], stdout, stderr)
		case "help":
			newFlagSet(&options{}, stderr).Usage()
			return exitOK
		}
	}

	o, err := parseArgs(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return exitError // the flag package already printed the problem
	}
	if o.version {
		fmt.Fprintln(stdout, "thane "+version)
		return exitOK
	}
	if err := validateOptions(o); err != nil {
		errorf(stderr, "%v", err)
		return exitError
	}

	// SIGTERM / SIGHUP / SIGQUIT end thane cleanly; SIGINT (Ctrl-C) is
	// handled by the ui package, which cancels only the running request.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	term := newTerminator(cancel)
	defer term.stop()

	code := start(ctx, o, term, stdout, stderr)
	if sig := term.signal(); sig != 0 {
		return 128 + sig
	}
	return code
}

// validateOptions checks flag combinations that need no configuration.
func validateOptions(o *options) error {
	if o.cont && o.resume != "" {
		return errors.New("use either -c or -resume, not both")
	}
	if o.noSess && (o.cont || o.resume != "") {
		return errors.New("-no-session cannot continue a session (-c or -resume)")
	}
	if o.maxSteps < 0 {
		return errors.New("-max-steps must be positive")
	}
	if o.mode != "" {
		if _, err := core.ParseMode(o.mode); err != nil {
			return err
		}
	}
	for _, d := range o.addDirs {
		if strings.TrimSpace(d) == "" {
			return errors.New("-add-dir needs a directory")
		}
	}
	return nil
}

// start builds everything and runs the REPL or the one-shot answer.
func start(ctx context.Context, o *options, term *terminator, stdout, stderr *os.File) int {
	cfgPath := o.config
	if cfgPath == "" {
		cfgPath = config.DefaultPath()
	}
	cfg, warnings, err := config.Load(cfgPath)
	for _, w := range warnings {
		warnf(stderr, "%s", w)
	}
	if err != nil {
		errorf(stderr, "%v", err)
		return exitError
	}

	// Command-line overrides.
	mode := cfg.Mode
	if o.mode != "" {
		mode, _ = core.ParseMode(o.mode) // validated already
	}
	maxSteps := cfg.MaxSteps
	if o.maxSteps > 0 {
		maxSteps = o.maxSteps
	}

	// One-shot prompt: arguments, or standard input when it is piped.
	stdinTTY := lineedit.IsTerminal(os.Stdin)
	var oncePrompt string
	if o.print {
		oncePrompt, err = promptFor(o.prompt, os.Stdin, stdinTTY)
		if err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
	}

	// Provider.
	name := o.provider
	if name == "" {
		if name, err = cfg.PickDefault(); err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
	}
	privHosts, localOnly := localOnlyHosts()
	if localOnly {
		// A private job: check here too, against the config this process
		// actually loaded, before anything is sent.
		if err := jobs.CheckLocal(name, cfg.Providers[name], privHosts); err != nil {
			errorf(stderr, "private job: %v", err)
			return exitError
		}
	}
	prov, window, err := buildProviderOpts(cfg, name, o.model, localOnly)
	if err != nil {
		errorf(stderr, "%v", err)
		errorf(stderr, "run `thane doctor` to check your providers, or pick another with -provider")
		return exitError
	}

	// Workspace: the current directory plus -add-dir directories.
	cwd, err := os.Getwd()
	if err != nil {
		errorf(stderr, "cannot determine the current directory: %v", err)
		return exitError
	}
	ws, err := tools.NewWorkspace(cwd, o.addDirs...)
	if err != nil {
		errorf(stderr, "workspace: %v", err)
		return exitError
	}
	dataDir := config.DataDir()
	histPath := ""
	if dataDir != "" {
		histPath = filepath.Join(dataDir, "history")
	}
	home, _ := os.UserHomeDir()
	for _, w := range protectThaneDirs(ws, home, cfgPath, dataDir, histPath) {
		warnf(stderr, "%s", w)
	}
	registry := tools.NewRegistry(append(fstools.New(ws), shell.New(ws, cfg.BashTimeout()))...)

	// The agent is created below; the session recorder asks it for the
	// current provider and model when it saves.
	var eng *agent.Agent
	var rec *session.Recorder
	if dataDir != "" && !o.noSess {
		rec, err = session.NewRecorder(filepath.Join(dataDir, "sessions"), ws.Root, func() (string, string) {
			p := eng.Provider()
			if p == nil {
				return "", ""
			}
			return p.Name(), p.Model()
		})
		if err != nil {
			warnf(stderr, "sessions will not be saved: %v", err)
			rec = nil
		} else {
			// Give up the session lock at exit (a lock left behind goes
			// stale and is taken over, but there is no need to wait).
			defer rec.Close()
		}
	} else if dataDir == "" {
		warnf(stderr, "no home directory: sessions and input history will not be saved")
	}

	var history []llm.Message
	switch {
	case rec == nil && (o.cont || o.resume != ""):
		errorf(stderr, "cannot resume: sessions are not available")
		return exitError
	case o.resume != "":
		if history, err = rec.Resume(o.resume); err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
		reportFork(rec, stderr)
	case o.cont:
		if id, ok := rec.Latest(); ok {
			if history, err = rec.Resume(id); err != nil {
				errorf(stderr, "%v", err)
				return exitError
			}
			reportFork(rec, stderr)
		} else {
			warnf(stderr, "no earlier session in this directory; starting a new one")
		}
	}

	// Input: the line editor on a terminal; otherwise the ui package's plain
	// reader (Reader nil). The REPL and the approval prompt share it.
	var reader core.LineReader
	var editor *lineedit.Editor
	if !o.print && stdinTTY {
		editor, err = lineedit.New(os.Stdin, stdout, histPath)
		if err != nil {
			warnf(stderr, "input history not loaded: %v", err)
			editor, err = lineedit.New(os.Stdin, stdout, "")
		}
		if err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
		defer editor.Close()
		term.onSignal(func() { editor.Close() }) // never leave the terminal raw
		reader = editor
	}
	// A prompt given on the command line without -p is the REPL's first
	// message.
	if !o.print && len(o.prompt) > 0 {
		first := strings.Join(o.prompt, " ")
		if reader == nil {
			// Piped input: one plain reader over stdin for everything.
			if editor, err = lineedit.New(os.Stdin, stdout, ""); err != nil {
				errorf(stderr, "%v", err)
				return exitError
			}
			reader = editor
		}
		reader = &firstLine{line: first, next: reader, out: stdout}
	}

	colorOut := stdout
	if o.print {
		colorOut = stderr // -p: stdout carries only the plain answer
	}
	uiOpts := ui.Options{
		Reader:        reader,
		In:            os.Stdin,
		Out:           stdout,
		Err:           stderr,
		Color:         useColor(o.noColor, colorOut),
		ShowThinking:  cfg.ShowThinking,
		Workspace:     ws.Root,
		Version:       version,
		ProviderNames: cfg.ProviderNames(),
		SwitchProvider: func(name string) (llm.Provider, int, error) {
			if localOnly {
				if err := jobs.CheckLocal(name, cfg.Providers[name], privHosts); err != nil {
					return nil, 0, err
				}
			}
			return buildProviderOpts(cfg, name, "", localOnly)
		},
		Tools:     registry,
		StepLimit: agent.ErrStepLimit,
	}
	if rec != nil {
		uiOpts.Sessions = rec // only a non-nil *Recorder (a nil one would not be a nil interface)
	}

	var approver core.Approver
	if o.print {
		approver = ui.NonInteractiveApprover(stderr)
	} else {
		approver = ui.NewTermApprover(uiOpts)
	}

	var persist func([]llm.Message)
	if rec != nil {
		var once sync.Once
		persist = func(h []llm.Message) {
			if err := rec.Save(h); err != nil {
				once.Do(func() { warnf(stderr, "session not saved: %v", err) })
			}
		}
	}

	eng = agent.New(agent.Config{
		Provider:      prov,
		ContextWindow: window,
		Tools:         registry,
		Workspace:     ws,
		Approver:      approver,
		Mode:          mode,
		MaxSteps:      maxSteps,
		Persist:       persist,
	})
	if len(history) > 0 {
		eng.LoadHistory(history)
	}
	uiOpts.Engine = eng

	if o.print {
		return onceExitCode(ctx, ui.RunOnce(ctx, uiOpts, oncePrompt), rec != nil, stderr)
	}

	if len(history) > 0 {
		fmt.Fprintf(stderr, "resumed session %s (%d messages)\n", rec.CurrentID(), len(history))
	}
	if err := ui.RunREPL(ctx, uiOpts); err != nil && ctx.Err() == nil {
		errorf(stderr, "%v", err)
		return exitError
	}
	return exitOK
}

// reportFork warns when the last Resume found the session locked by another
// live thane process and therefore continued it under a new id (see
// session.Recorder.ForkedFrom): the two processes must not overwrite each
// other's history, so this one writes a copy.
func reportFork(rec *session.Recorder, stderr io.Writer) {
	id, pid, ok := rec.ForkedFrom()
	if !ok {
		return
	}
	owner := "another thane process"
	if pid > 0 {
		owner = fmt.Sprintf("another thane process (pid %d)", pid)
	}
	warnf(stderr, "session %s is in use by %s; continuing in a new session %s", id, owner, rec.CurrentID())
}

// onceExitCode reports how a -p run ended and returns thane's exit code.
// resumable says whether the session was saved (thane -c can go on).
func onceExitCode(ctx context.Context, err error, resumable bool, stderr io.Writer) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, agent.ErrStepLimit):
		// The task is unfinished: exit non-zero so scripts notice.
		hint := "raise -max-steps"
		if resumable {
			hint += `, or continue with: thane -c -p "continue"`
		}
		fmt.Fprintf(stderr, "thane: stopped at the step limit before the task was done; %s\n", hint)
		return exitStepLimit
	case errors.Is(err, context.Canceled):
		if ctx.Err() == nil { // Ctrl-C, not SIGTERM
			fmt.Fprintln(stderr, "thane: interrupted")
		}
		return exitInterrupt
	default:
		errorf(stderr, "%v", err)
		return exitError
	}
}

// promptFor returns the -p prompt: the arguments, or all of standard input
// when there are none and stdin is not a terminal.
func promptFor(args []string, stdin io.Reader, stdinTTY bool) (string, error) {
	if p := strings.TrimSpace(strings.Join(args, " ")); p != "" {
		return p, nil
	}
	if stdinTTY {
		return "", errors.New("-p needs a prompt: thane -p \"what to do\" (or pipe it on stdin)")
	}
	data, err := io.ReadAll(io.LimitReader(stdin, maxStdinPrompt+1))
	if err != nil {
		return "", fmt.Errorf("reading the prompt from stdin: %v", err)
	}
	if len(data) > maxStdinPrompt {
		return "", fmt.Errorf("the prompt on stdin is larger than %d MiB", maxStdinPrompt>>20)
	}
	p := strings.TrimSpace(string(data))
	if p == "" {
		return "", errors.New("-p: the prompt on stdin is empty")
	}
	return p, nil
}

// useColor decides whether to colour output written to f.
func useColor(noColor bool, f *os.File) bool {
	if noColor || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return lineedit.IsTerminal(f)
}

// firstLine returns line from its first ReadLine (echoing it after the
// prompt, as if typed), then reads from next.
type firstLine struct {
	line string
	used bool
	next core.LineReader
	out  io.Writer
}

func (f *firstLine) ReadLine(prompt string) (string, error) {
	if !f.used {
		f.used = true
		fmt.Fprintf(f.out, "%s%s\n", prompt, sanitize(f.line))
		return f.line, nil
	}
	return f.next.ReadLine(prompt)
}

// ReadLineNoHistory implements ui.NoHistoryReader by forwarding to next
// when it can (the approval prompt reads through this wrapper, and its
// answers must stay out of the input history).
func (f *firstLine) ReadLineNoHistory(prompt string) (string, error) {
	if nh, ok := f.next.(ui.NoHistoryReader); ok && f.used {
		return nh.ReadLineNoHistory(prompt)
	}
	return f.ReadLine(prompt)
}

var (
	_ ui.NoHistoryReader = (*firstLine)(nil)
	_ ui.NoHistoryReader = (*lineedit.Editor)(nil)
)

// terminatingSignals end thane cleanly. SIGQUIT (Ctrl-\ while a request
// runs) is among them: left to the Go runtime it would exit at once with a
// goroutine dump, skipping the clean-up, and a running bash command (in its
// own session, so the key never reaches it) would be left running with no
// timeout.
var terminatingSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}

// terminator turns a terminating signal into a cancelled context, which
// stops the running request and kills a running command's process group.
// It also runs the registered clean-ups (restoring the terminal). If thane
// has not finished a few seconds later (for example it is blocked reading
// the terminal), it exits.
type terminator struct {
	cancel  context.CancelFunc
	sigs    chan os.Signal
	done    chan struct{}
	got     atomic.Int32
	mu      sync.Mutex
	cleanup []func()
}

// grace is how long a terminated thane waits for the running request (and a
// shell tool's process group, which gets SIGTERM then SIGKILL after 2 s) to
// stop before exiting anyway.
const grace = 3 * time.Second

func newTerminator(cancel context.CancelFunc) *terminator {
	t := &terminator{cancel: cancel, sigs: make(chan os.Signal, 1), done: make(chan struct{})}
	// A signal ignored when thane started stays ignored: under nohup, SIGHUP
	// is set to SIG_IGN and must not end thane when the terminal goes away.
	var sigs []os.Signal
	for _, s := range terminatingSignals {
		if !signal.Ignored(s) {
			sigs = append(sigs, s)
		}
	}
	if len(sigs) > 0 {
		signal.Notify(t.sigs, sigs...)
	}
	go t.loop()
	return t
}

func (t *terminator) loop() {
	select {
	case s := <-t.sigs:
		n := 1
		if ss, ok := s.(syscall.Signal); ok {
			n = int(ss)
		}
		t.got.Store(int32(n))
		t.cancel()
		t.runCleanup()
		select {
		case <-t.done:
		case <-time.After(grace):
			os.Exit(128 + n)
		}
	case <-t.done:
	}
}

// onSignal registers f to run when a terminating signal arrives.
func (t *terminator) onSignal(f func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanup = append(t.cleanup, f)
}

func (t *terminator) runCleanup() {
	t.mu.Lock()
	fs := append([]func(){}, t.cleanup...)
	t.mu.Unlock()
	for _, f := range fs {
		f()
	}
}

// signal is the number of the terminating signal received, or 0.
func (t *terminator) signal() int { return int(t.got.Load()) }

func (t *terminator) stop() {
	signal.Stop(t.sigs)
	select {
	case <-t.done:
	default:
		close(t.done)
	}
}

// errorf prints "thane: <message>" on w. Messages may contain text from
// outside thane (provider error bodies), so control characters are removed.
func errorf(w io.Writer, format string, a ...any) {
	fmt.Fprintln(w, "thane: "+sanitize(fmt.Sprintf(format, a...)))
}

// warnf prints "thane: warning: <message>" on w.
func warnf(w io.Writer, format string, a ...any) {
	fmt.Fprintln(w, "thane: warning: "+sanitize(fmt.Sprintf(format, a...)))
}

// sanitize replaces control characters (except newline and tab) so text
// from a server cannot move the cursor or recolour the terminal.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			return '?'
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069: // bidi controls
			return '?'
		}
		return r
	}, s)
}
