// Package agent runs the conversation loop: it sends the history to the
// model, executes the tool calls the model asks for (every one of them
// through the permission gate), feeds the results back, and repeats until
// the model ends its turn.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// DefaultMaxSteps is the number of model calls one Run may make when
// Config.MaxSteps is not set.
const DefaultMaxSteps = 60

// ErrStepLimit is returned (wrapped) by Run when it stops because the step
// limit was reached. History is left consistent, so the next Run continues.
var ErrStepLimit = errors.New("step limit reached")

// compactPercent: auto-compaction starts when the context is more than this
// percentage of the provider's context window.
const compactPercent = 85

// Config configures an Agent.
type Config struct {
	Provider      llm.Provider
	ContextWindow int // tokens; 0 = unknown (no auto-compaction)
	Tools         *tools.Registry
	Workspace     *tools.Workspace
	Approver      core.Approver
	Mode          core.Mode
	MaxSteps      int                 // model calls per Run; default 60
	Persist       func([]llm.Message) // called after every step; may be nil
	Now           func() time.Time    // nil = time.Now
}

// Agent is the conversation engine. It implements core.Engine and, like
// that interface says, is not safe for concurrent use: only one method may
// run at a time.
type Agent struct {
	cfg      Config
	provider llm.Provider
	window   int
	mode     core.Mode
	history  []llm.Message
	// allowed holds the SessionKeys the user allowed "for this session".
	allowed map[string]bool
	stats   core.Stats
	// sizedLen is how many history messages the last model call's input
	// token count covers; messages after it are estimated (see contextUsed).
	sizedLen int
	// noted holds the system-prompt notes already shown, so a skipped
	// instruction file is reported once, not on every Run.
	noted map[string]bool
}

var _ core.Engine = (*Agent)(nil)

// New builds an Agent. Missing optional fields get defaults: no tools, mode
// ask, 60 steps, time.Now.
func New(cfg Config) *Agent {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = DefaultMaxSteps
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Tools == nil {
		cfg.Tools = tools.NewRegistry()
	}
	mode := cfg.Mode
	if mode == "" {
		mode = core.ModeAsk
	}
	return &Agent{
		cfg:      cfg,
		provider: cfg.Provider,
		window:   cfg.ContextWindow,
		mode:     mode,
		allowed:  map[string]bool{},
		noted:    map[string]bool{},
	}
}

// Run adds input as a user message and loops until the model ends its turn,
// the step limit is hit, or ctx is cancelled. On cancellation it returns
// ctx.Err() and leaves the history consistent: every tool call has a result
// and the history ends with an assistant message. At the step limit it
// returns an error wrapping ErrStepLimit; the history then ends with the
// last tool results, and the next Run's input joins that message.
func (a *Agent) Run(ctx context.Context, input string, obs core.Observer) error {
	if obs == nil {
		obs = nopObserver{}
	}
	if a.provider == nil {
		return errors.New("agent: no provider configured")
	}
	if strings.TrimSpace(input) == "" {
		return errors.New("agent: empty input")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Compact before adding the new input so the request stays verbatim.
	compactFailed := false
	if a.needsCompaction() {
		if err := a.autoCompact(ctx, obs, ""); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			compactFailed = true // reported by autoCompact; try the call anyway
		}
	}
	a.appendUserText(input)

	system, notes := buildSystemPrompt(a.cfg.Workspace, a.cfg.Tools.Names(), a.cfg.Now())
	for _, n := range notes {
		if a.noted == nil {
			a.noted = map[string]bool{}
		}
		if !a.noted[n] {
			a.noted[n] = true
			obs.OnInfo(n)
		}
	}
	specs := a.cfg.Tools.Specs()

	for step := 0; step < a.cfg.MaxSteps; step++ {
		if step > 0 && !compactFailed && a.needsCompaction() {
			// This Run's input is part of the history being replaced; hand
			// it to the summarizer separately (the transcript may be cut
			// right where it sits) and repeat it after the summary.
			if err := a.autoCompact(ctx, obs, input); err != nil {
				if ctx.Err() != nil {
					return a.interrupted(ctx)
				}
				compactFailed = true
			} else {
				// The history now ends with the assistant's acknowledgement;
				// give the model a user turn to continue from.
				a.appendUserText(continueText(input))
			}
		}
		if ctx.Err() != nil {
			return a.interrupted(ctx)
		}

		resp, err := a.callModel(ctx, system, specs, obs)
		if err != nil {
			if ctx.Err() != nil {
				return a.interrupted(ctx)
			}
			a.history = append(a.history, assistantText("(error: "+tools.Truncate(err.Error(), 1000)+")"))
			a.persist()
			return err
		}

		msg := cleanAssistant(resp.Message)
		a.history = append(a.history, msg)
		shown := *resp
		shown.Message = msg
		obs.OnResponse(&shown)

		calls := msg.ToolCalls()
		if len(calls) == 0 {
			a.persist()
			return nil
		}
		results := a.runTools(ctx, calls, obs)
		a.history = append(a.history, llm.Message{Role: llm.RoleUser, Blocks: results})
		if ctx.Err() != nil {
			return a.interrupted(ctx)
		}
		a.persist()
	}
	// The UI explains how to continue (it differs between the REPL and -p),
	// so there is no OnInfo here. The history ends with tool results and was
	// persisted after the last step; the next Run continues from it.
	return fmt.Errorf("%w: stopped after %d model calls", ErrStepLimit, a.cfg.MaxSteps)
}

// callModel makes one model call with the current history and records its
// usage.
func (a *Agent) callModel(ctx context.Context, system string, specs []llm.ToolSpec, obs core.Observer) (*llm.Response, error) {
	req := llm.Request{
		System:   system,
		Messages: a.History(),
		Tools:    specs,
	}
	a.stats.Requests++
	resp, err := a.provider.Stream(ctx, req, obs.OnStreamEvent)
	if err == nil && resp == nil {
		err = errors.New("provider returned no response")
	}
	if err != nil {
		return nil, err
	}
	a.stats.Usage = a.stats.Usage.Add(resp.Usage)
	if in := contextTokens(resp.Usage); in > 0 {
		a.stats.LastInputTokens = in
		a.sizedLen = len(req.Messages)
	} else {
		// No measurement (e.g. an OpenAI-compatible server that sends no
		// usage). Zero would count the whole history as empty and
		// auto-compaction would never start; estimate it all instead.
		a.stats.LastInputTokens = 0
		a.sizedLen = 0
	}
	return resp, nil
}

// interrupted finishes a cancelled Run: if the history ends with a user
// message (the model call was interrupted, or tool results were just
// added) it appends an assistant "(interrupted)" so roles keep alternating.
func (a *Agent) interrupted(ctx context.Context) error {
	if n := len(a.history); n > 0 && a.history[n-1].Role == llm.RoleUser {
		a.history = append(a.history, assistantText("(interrupted)"))
	}
	a.persist()
	return ctx.Err()
}

// appendUserText adds a user text turn. If the history already ends with a
// user message (tool results after a step limit, a loaded history) the text
// joins that message, so roles always alternate.
func (a *Agent) appendUserText(s string) {
	if n := len(a.history); n > 0 && a.history[n-1].Role == llm.RoleUser {
		last := a.history[n-1]
		blocks := append(append([]llm.Block(nil), last.Blocks...), llm.Block{Type: llm.BlockText, Text: s})
		a.history[n-1] = llm.Message{Role: llm.RoleUser, Blocks: blocks}
		return
	}
	a.history = append(a.history, llm.UserText(s))
}

func (a *Agent) persist() {
	if a.cfg.Persist != nil {
		a.cfg.Persist(a.History())
	}
}

// Reset clears the history, the statistics and the session approvals.
func (a *Agent) Reset() {
	a.history = nil
	a.allowed = map[string]bool{}
	a.stats = core.Stats{}
	a.sizedLen = 0
}

// History returns a copy of the conversation.
func (a *Agent) History() []llm.Message {
	return append([]llm.Message(nil), a.history...)
}

// LoadHistory replaces the conversation (e.g. a resumed session). Tool calls
// left without a result are answered so providers accept the history.
func (a *Agent) LoadHistory(h []llm.Message) {
	a.history = repairHistory(h)
	a.stats.LastInputTokens = 0
	a.sizedLen = 0
}

// Provider returns the current model provider.
func (a *Agent) Provider() llm.Provider { return a.provider }

// SetProvider switches the model provider; the history is kept.
func (a *Agent) SetProvider(p llm.Provider, contextWindow int) {
	a.provider = p
	a.window = contextWindow
}

// Mode returns the permission mode.
func (a *Agent) Mode() core.Mode { return a.mode }

// SetMode changes the permission mode for the following tool calls.
func (a *Agent) SetMode(m core.Mode) { a.mode = m }

// Stats summarises the session so far.
func (a *Agent) Stats() core.Stats {
	s := a.stats
	s.ContextWindow = a.window
	return s
}

// contextTokens is how much of the context window a call used. Every
// adapter reports the whole prompt, cached part included, in InputTokens
// (CacheReadTokens and CacheWriteTokens are parts of it), so this is the
// same for all providers.
func contextTokens(u llm.Usage) int {
	return u.InputTokens
}

// contextUsed estimates the size of the next request: the last call's input
// tokens plus a rough estimate for the messages added since (the model's
// answer, tool results). With no measurement yet (new provider, loaded or
// compacted history) the whole history is estimated.
func (a *Agent) contextUsed() int {
	measured := min(a.sizedLen, len(a.history))
	return a.stats.LastInputTokens + estimateTokens(a.history[measured:])
}

func (a *Agent) needsCompaction() bool {
	if a.window <= 0 || len(a.history) == 0 {
		return false
	}
	return a.contextUsed()*100 > a.window*compactPercent
}

// estimateTokens guesses a token count at about four bytes per token.
func estimateTokens(h []llm.Message) int {
	n := 0
	for _, m := range h {
		for _, b := range m.Blocks {
			n += len(b.Text) + len(b.ToolName) + len(b.ToolInput) + len(b.ToolOutput)
		}
	}
	return (n + 3) / 4
}

func assistantText(s string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: s}}}
}

// cleanAssistant makes a model response safe to keep in the history: role
// assistant, no empty text or thinking blocks, no tool results, tool-call ids
// that are valid and unique, tool inputs that are JSON objects, and never an
// empty message.
func cleanAssistant(m llm.Message) llm.Message {
	out := llm.Message{Role: llm.RoleAssistant}
	used := map[string]bool{}
	hasContent := false
	for _, b := range m.Blocks {
		switch b.Type {
		case llm.BlockText:
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			hasContent = true
		case llm.BlockThinking:
			// Keep signed or redacted thinking even without text (providers
			// need it echoed back); drop truly empty blocks.
			if b.Text == "" && len(b.Meta) == 0 {
				continue
			}
		case llm.BlockToolCall:
			b = normalizeCall(b, used)
			hasContent = true
		default:
			continue // tool results never belong in an assistant message
		}
		out.Blocks = append(out.Blocks, b)
	}
	if !hasContent {
		out.Blocks = append(out.Blocks, llm.Block{Type: llm.BlockText, Text: "(no content)"})
	}
	return out
}

// normalizeCall enforces the llm.Block invariants on a tool_call: its id
// matches ^[A-Za-z0-9_-]{1,64}$ and is unique within the message, and its
// input is a JSON object (anything else is kept in Meta["raw_arguments"]
// and reported to the model as invalid arguments).
func normalizeCall(b llm.Block, used map[string]bool) llm.Block {
	if !validCallID(b.ToolCallID) || used[b.ToolCallID] {
		for n := len(used) + 1; ; n++ {
			id := fmt.Sprintf("call_%d", n)
			if !used[id] {
				b.ToolCallID = id
				break
			}
		}
	}
	used[b.ToolCallID] = true

	in := strings.TrimSpace(string(b.ToolInput))
	switch {
	case in == "" || in == "null":
		b.ToolInput = json.RawMessage("{}")
	case !strings.HasPrefix(in, "{") || !json.Valid([]byte(in)):
		meta := make(map[string]string, len(b.Meta)+1)
		for k, v := range b.Meta {
			meta[k] = v
		}
		if _, ok := meta["raw_arguments"]; !ok {
			meta["raw_arguments"] = string(b.ToolInput)
		}
		b.Meta = meta
		b.ToolInput = json.RawMessage("{}")
	}
	return b
}

func validCallID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// repairHistory returns a copy of h in which every tool_call of an
// assistant message is answered by a tool_result in the next (user)
// message. Missing results are added as errors. Histories written by this
// package are already complete; this guards against crashes and hand edits.
func repairHistory(h []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(h))
	for i := 0; i < len(h); i++ {
		m := h[i]
		out = append(out, m)
		calls := m.ToolCalls()
		if m.Role != llm.RoleAssistant || len(calls) == 0 {
			continue
		}
		next := llm.Message{Role: llm.RoleUser}
		if i+1 < len(h) && h[i+1].Role == llm.RoleUser {
			next = h[i+1]
			i++
		}
		answered := map[string]bool{}
		for _, b := range next.Blocks {
			if b.Type == llm.BlockToolResult {
				answered[b.ToolCallID] = true
			}
		}
		var missing []llm.Block
		for _, c := range calls {
			if !answered[c.ToolCallID] {
				missing = append(missing, llm.Block{
					Type: llm.BlockToolResult, ToolCallID: c.ToolCallID, ToolName: c.ToolName,
					ToolOutput: "(no result: the session ended before this call finished)", IsError: true,
				})
			}
		}
		if len(missing) > 0 {
			// Results go first, before any user text (providers expect that).
			next.Blocks = append(missing, next.Blocks...)
		}
		out = append(out, next)
	}
	return out
}

// nopObserver is used when Run or Compact gets a nil Observer.
type nopObserver struct{}

func (nopObserver) OnStreamEvent(llm.Event)                           {}
func (nopObserver) OnResponse(*llm.Response)                          {}
func (nopObserver) OnToolStart(tools.Call, tools.Preview)             {}
func (nopObserver) OnToolEnd(tools.Call, tools.Preview, tools.Result) {}
func (nopObserver) OnInfo(string)                                     {}
