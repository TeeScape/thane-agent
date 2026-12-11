package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// step is one scripted provider call.
type step struct {
	resp   *llm.Response
	events []llm.Event
	err    error
	// hang makes Stream cancel the run (through fakeProvider.cancel) and
	// then wait for ctx, like a stream interrupted by Ctrl-C.
	hang bool
}

// fakeProvider replays scripted steps and records every request.
type fakeProvider struct {
	mu     sync.Mutex
	typ    string
	model  string
	steps  []step
	reqs   []llm.Request
	cancel context.CancelFunc
}

func (f *fakeProvider) Name() string          { return "fake" }
func (f *fakeProvider) Type() string          { return f.typ }
func (f *fakeProvider) Model() string         { return f.model }
func (f *fakeProvider) SetModel(model string) { f.model = model }

func (f *fakeProvider) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	f.mu.Lock()
	// Copy the messages so later history changes do not alter the record.
	req.Messages = append([]llm.Message(nil), req.Messages...)
	f.reqs = append(f.reqs, req)
	if len(f.steps) == 0 {
		f.mu.Unlock()
		return nil, errors.New("fake: no more scripted steps")
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	f.mu.Unlock()

	for _, e := range s.events {
		if onEvent != nil {
			onEvent(e)
		}
	}
	if s.hang {
		f.cancel()
		<-ctx.Done()
		return nil, fmt.Errorf("fake stream: %w", ctx.Err())
	}
	return s.resp, s.err
}

func (f *fakeProvider) requests() []llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llm.Request(nil), f.reqs...)
}

// Response builders.

func textResp(s string) step {
	return step{resp: &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: s}}},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	}}
}

func toolResp(calls ...llm.Block) step {
	return step{resp: &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Blocks: calls},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	}}
}

func withUsage(s step, in int) step {
	s.resp.Usage.InputTokens = in
	return s
}

func call(id, name, input string) llm.Block {
	return llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(input)}
}

// fakeTool is a configurable tools.Tool.
type fakeTool struct {
	name       string
	risk       tools.Risk
	sensitive  bool
	sessionKey string
	previewErr error
	run        func(ctx context.Context, in json.RawMessage) tools.Result
	panicRun   bool

	mu   sync.Mutex
	runs []string // inputs it ran with
}

func (t *fakeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: t.name, Description: "fake " + t.name, Parameters: tools.Schema(map[string]any{})}
}

func (t *fakeTool) Preview(ctx context.Context, in json.RawMessage) (tools.Preview, error) {
	if t.previewErr != nil {
		return tools.Preview{}, t.previewErr
	}
	return tools.Preview{Risk: t.risk, Summary: t.name + " " + string(in), Sensitive: t.sensitive, SessionKey: t.sessionKey}, nil
}

func (t *fakeTool) Run(ctx context.Context, in json.RawMessage) tools.Result {
	t.mu.Lock()
	t.runs = append(t.runs, string(in))
	t.mu.Unlock()
	if t.panicRun {
		panic("boom")
	}
	if t.run != nil {
		return t.run(ctx, in)
	}
	return tools.Result{Output: t.name + " ok"}
}

func (t *fakeTool) runCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.runs)
}

// fakeApprover answers with scripted approvals (the last one repeats) and
// records what it was asked.
type fakeApprover struct {
	answers []core.Approval
	asked   []tools.Call
	// hook, when set, runs before answering (e.g. to cancel the context).
	hook func()
}

func (a *fakeApprover) Approve(ctx context.Context, c tools.Call, p tools.Preview) core.Approval {
	a.asked = append(a.asked, c)
	if a.hook != nil {
		a.hook()
	}
	if ctx.Err() != nil {
		return core.Approval{Decision: core.Deny}
	}
	if len(a.answers) == 0 {
		return core.Approval{Decision: core.Deny}
	}
	ans := a.answers[0]
	if len(a.answers) > 1 {
		a.answers = a.answers[1:]
	}
	return ans
}

// recObserver records everything the agent reports.
type recObserver struct {
	events    []llm.Event
	responses int
	started   []string
	ended     []tools.Result
	infos     []string
}

func (o *recObserver) OnStreamEvent(e llm.Event)  { o.events = append(o.events, e) }
func (o *recObserver) OnResponse(r *llm.Response) { o.responses++ }
func (o *recObserver) OnToolStart(c tools.Call, p tools.Preview) {
	o.started = append(o.started, c.Name)
}
func (o *recObserver) OnToolEnd(c tools.Call, p tools.Preview, r tools.Result) {
	o.ended = append(o.ended, r)
}
func (o *recObserver) OnInfo(msg string) { o.infos = append(o.infos, msg) }

// harness wires an agent to fakes.
type harness struct {
	t        *testing.T
	prov     *fakeProvider
	appr     *fakeApprover
	obs      *recObserver
	agent    *Agent
	persists [][]llm.Message
	ctx      context.Context
	cancel   context.CancelFunc
}

func newHarness(t *testing.T, mode core.Mode, ts ...tools.Tool) *harness {
	t.Helper()
	// Keep the user's real ~/.config/thane/AGENTS.md out of the tests.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := &harness{t: t, appr: &fakeApprover{}, obs: &recObserver{}, ctx: ctx, cancel: cancel}
	h.prov = &fakeProvider{typ: "openai", model: "m", cancel: cancel}
	h.agent = New(Config{
		Provider: h.prov,
		Tools:    tools.NewRegistry(ts...),
		Approver: h.appr,
		Mode:     mode,
		Persist:  func(m []llm.Message) { h.persists = append(h.persists, m) },
	})
	return h
}

func (h *harness) script(steps ...step) { h.prov.steps = append(h.prov.steps, steps...) }

func (h *harness) run(input string) error {
	return h.agent.Run(h.ctx, input, h.obs)
}

// checkInvariants verifies the history rules every provider relies on:
// roles alternate starting with user, every tool_call is answered in the
// next message by exactly one result with its id, and results only answer
// calls of the previous message.
func checkInvariants(t *testing.T, hist []llm.Message) {
	t.Helper()
	for i, m := range hist {
		want := llm.RoleUser
		if i%2 == 1 {
			want = llm.RoleAssistant
		}
		if m.Role != want {
			t.Fatalf("message %d has role %s, want %s\n%s", i, m.Role, want, dump(hist))
		}
		if len(m.Blocks) == 0 {
			t.Fatalf("message %d is empty", i)
		}
		results := map[string]int{}
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolResult {
				results[b.ToolCallID]++
			}
		}
		var prevCalls []llm.Block
		if i > 0 {
			prevCalls = hist[i-1].ToolCalls()
		}
		for _, c := range prevCalls {
			if results[c.ToolCallID] != 1 {
				t.Fatalf("call %s in message %d has %d results in message %d\n%s",
					c.ToolCallID, i-1, results[c.ToolCallID], i, dump(hist))
			}
			delete(results, c.ToolCallID)
		}
		if len(results) > 0 {
			t.Fatalf("message %d has results for unknown calls: %v", i, results)
		}
	}
	if n := len(hist); n > 0 && len(hist[n-1].ToolCalls()) > 0 {
		t.Fatalf("history ends with unanswered tool calls\n%s", dump(hist))
	}
}

func dump(hist []llm.Message) string {
	var b strings.Builder
	for i, m := range hist {
		fmt.Fprintf(&b, "%d %s:", i, m.Role)
		for _, bl := range m.Blocks {
			switch bl.Type {
			case llm.BlockText:
				fmt.Fprintf(&b, " text(%q)", bl.Text)
			case llm.BlockToolCall:
				fmt.Fprintf(&b, " call(%s %s)", bl.ToolCallID, bl.ToolName)
			case llm.BlockToolResult:
				fmt.Fprintf(&b, " result(%s %q)", bl.ToolCallID, bl.ToolOutput)
			default:
				fmt.Fprintf(&b, " %s", bl.Type)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// results returns the tool_result blocks of message i.
func results(t *testing.T, hist []llm.Message, i int) []llm.Block {
	t.Helper()
	if i >= len(hist) {
		t.Fatalf("no message %d\n%s", i, dump(hist))
	}
	var out []llm.Block
	for _, b := range hist[i].Blocks {
		if b.Type == llm.BlockToolResult {
			out = append(out, b)
		}
	}
	return out
}
