// Package ui is thane's terminal front end: the interactive REPL and its
// slash commands, the streaming printer (a core.Observer), the approval
// prompt (a core.Approver) and the one-shot -p mode.
//
// Everything printed that comes from outside thane (model text, tool output,
// file contents shown in diffs, error messages, model and session names)
// goes through clean first, so it cannot drive the terminal with escape
// sequences. Colour is plain ANSI SGR, used only when Options.Color is set
// and the NO_COLOR environment variable is empty.
package ui

import (
	"io"
	"os"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// Options configures the REPL, the one-shot mode, the printer and the
// approver.
type Options struct {
	Engine        core.Engine
	Reader        core.LineReader // nil = plain line reader on In
	In            io.Reader       // nil = os.Stdin
	Out, Err      io.Writer       // nil = os.Stdout, os.Stderr
	Color         bool
	ShowThinking  bool
	Workspace     string
	Version       string
	ProviderNames []string
	// SwitchProvider builds a provider by config name.
	SwitchProvider func(name string) (llm.Provider, int /*context window*/, error)
	Sessions       core.Sessions // may be nil

	// The fields below are additions to the DESIGN.md struct.

	// Tools is listed by /tools; nil = no list available.
	Tools *tools.Registry
	// Interrupts replaces os/signal (tests). It is called once per REPL or
	// one-shot run and returns a channel that receives a value for every
	// Ctrl-C plus a function that stops delivery. nil = SIGINT via
	// os/signal.Notify.
	Interrupts func() (<-chan os.Signal, func())
	// StepLimit is the error Engine.Run returns (wrapped) when it stops at
	// its step limit (agent.ErrStepLimit); nil = not reported. The REPL
	// shows it as a note rather than a failure, since the next message
	// continues the task; RunOnce returns it like any other error.
	StepLimit error
}

// withDefaults fills in the standard streams for nil fields.
func withDefaults(o Options) Options {
	if o.In == nil {
		o.In = os.Stdin
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Err == nil {
		o.Err = os.Stderr
	}
	return o
}

// colorEnabled honours both Options.Color and NO_COLOR (https://no-color.org:
// any non-empty value disables colour).
func colorEnabled(o Options) bool {
	return o.Color && os.Getenv("NO_COLOR") == ""
}

// readerFor returns o.Reader or a plain reader on o.In.
func readerFor(o Options) core.LineReader {
	if o.Reader != nil {
		return o.Reader
	}
	return newPlainReader(o.In, o.Out)
}
