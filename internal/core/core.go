// Package core holds the small interfaces that connect the agent loop to
// the user interface, so neither depends on the other.
package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// Mode is the permission mode: which tool risks run without asking.
type Mode string

const (
	ModeReadOnly Mode = "readonly"  // reads run; writes and exec are refused outright
	ModeAsk      Mode = "ask"       // reads run; writes and exec ask (default)
	ModeAutoEdit Mode = "auto-edit" // reads and writes run; exec asks
	ModeYolo     Mode = "yolo"      // everything runs without asking
)

// Modes lists the modes in increasing order of trust.
var Modes = []Mode{ModeReadOnly, ModeAsk, ModeAutoEdit, ModeYolo}

// ParseMode validates a mode name.
func ParseMode(s string) (Mode, error) {
	for _, m := range Modes {
		if string(m) == s {
			return m, nil
		}
	}
	return "", fmt.Errorf("unknown mode %q (want readonly, ask, auto-edit or yolo)", s)
}

// Need is what the mode requires for a given preview.
type Need int

const (
	NeedNone    Need = iota // run without asking
	NeedApprove             // ask the user
	NeedRefuse              // refuse without asking
)

// Requirement applies the mode to a preview. Sensitive calls always ask
// (they would send secrets to the provider), even in yolo mode; readonly
// refuses writes and exec even if sensitive.
func (m Mode) Requirement(p tools.Preview) Need {
	if m == ModeReadOnly && p.Risk != tools.RiskRead {
		return NeedRefuse
	}
	if p.Sensitive {
		return NeedApprove
	}
	switch m {
	case ModeYolo:
		return NeedNone
	case ModeAutoEdit:
		if p.Risk == tools.RiskExec {
			return NeedApprove
		}
		return NeedNone
	case ModeReadOnly:
		return NeedNone
	default: // ModeAsk and anything unknown
		if p.Risk == tools.RiskRead {
			return NeedNone
		}
		return NeedApprove
	}
}

// Decision is the user's answer to an approval prompt.
type Decision int

const (
	Deny         Decision = iota
	AllowOnce             // run this call
	AllowSession          // run this call and, for the rest of the session, calls with the same Preview.SessionKey
)

// Approval is a Decision plus optional feedback that is passed to the
// model (e.g. "no, use the other file").
type Approval struct {
	Decision Decision
	Feedback string
}

// Approver asks the user. Implementations must return Deny when ctx is
// cancelled. AllowSession must never be honoured for Sensitive previews
// (the agent treats it as AllowOnce).
type Approver interface {
	Approve(ctx context.Context, call tools.Call, p tools.Preview) Approval
}

// Observer receives what the agent is doing, for display. Calls are made
// from the goroutine running Engine.Run, in order.
type Observer interface {
	// OnStreamEvent forwards provider streaming events (text as it arrives).
	OnStreamEvent(e llm.Event)
	// OnResponse marks the end of one model response.
	OnResponse(resp *llm.Response)
	// OnToolStart is called after approval, just before a tool runs.
	OnToolStart(call tools.Call, p tools.Preview)
	// OnToolEnd is called with the result sent back to the model (also for
	// denied, refused and invalid calls).
	OnToolEnd(call tools.Call, p tools.Preview, r tools.Result)
	// OnInfo reports agent status (compaction, step limit, ...).
	OnInfo(msg string)
}

// Stats summarises a session.
type Stats struct {
	Requests        int       // model calls made
	Usage           llm.Usage // summed over the session
	LastInputTokens int       // input tokens of the latest call (context size)
	ContextWindow   int       // provider context window, 0 = unknown
}

// ErrInterrupt is returned by a LineReader when the user presses Ctrl-C.
var ErrInterrupt = errors.New("interrupted")

// LineReader reads one line of user input. It returns io.EOF on Ctrl-D at
// an empty line and ErrInterrupt on Ctrl-C. A returned line may contain
// newlines (pasted text, continuation lines).
type LineReader interface {
	ReadLine(prompt string) (string, error)
}

// SessionInfo describes a saved session.
type SessionInfo struct {
	ID       string
	Title    string // first user message, shortened
	Provider string
	Model    string
	Updated  time.Time
	Messages int
}

// Sessions is the session store as the UI sees it. Saving is done by the
// agent through its Persist callback; the store knows the current id.
type Sessions interface {
	CurrentID() string
	// List returns this workspace's sessions, newest first.
	List() ([]SessionInfo, error)
	// Resume makes id (or a unique prefix of it) current and returns its
	// history.
	Resume(id string) ([]llm.Message, error)
	// New starts a fresh session id (used by /clear).
	New()
}

// Engine is the agent as the UI sees it. Methods other than Run must not
// be called while Run is in progress.
type Engine interface {
	// Run adds input as a user message and loops (model call, tools, ...)
	// until the model ends its turn, the step limit is hit, or ctx is
	// cancelled (then it returns ctx.Err() and leaves history consistent).
	Run(ctx context.Context, input string, obs Observer) error
	// Compact replaces the history with a model-written summary.
	Compact(ctx context.Context, obs Observer) error
	// Reset clears the history and session approvals.
	Reset()
	History() []llm.Message
	LoadHistory(h []llm.Message)
	Provider() llm.Provider
	SetProvider(p llm.Provider, contextWindow int)
	Mode() Mode
	SetMode(m Mode)
	Stats() Stats
}
