package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

func TestMultiStepToolLoop(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, read)
	first := toolResp(call("c1", "read", `{"path":"a"}`), call("c2", "read", `{"path":"b"}`))
	first.resp.Message.Blocks = append([]llm.Block{{Type: llm.BlockText, Text: "Let me look."}}, first.resp.Message.Blocks...)
	first.events = []llm.Event{{Type: llm.EventTextDelta, Text: "Let me look."}}
	h.script(
		first,
		toolResp(call("c3", "read", `{"path":"c"}`)),
		textResp("Done."),
	)
	if err := h.run("look at a and b"); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 6 {
		t.Fatalf("want 6 messages\n%s", dump(hist))
	}
	if got := hist[5].Text(); got != "Done." {
		t.Fatalf("final text %q", got)
	}
	rs := results(t, hist, 2)
	if len(rs) != 2 || rs[0].ToolCallID != "c1" || rs[1].ToolCallID != "c2" || rs[0].ToolOutput != "read ok" {
		t.Fatalf("results not in call order: %+v", rs)
	}
	if read.runCount() != 3 {
		t.Fatalf("tool ran %d times", read.runCount())
	}
	if len(h.appr.asked) != 0 {
		t.Fatal("reads must not ask in ask mode")
	}

	reqs := h.prov.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests", len(reqs))
	}
	if !strings.Contains(reqs[0].System, "You are thane") || len(reqs[0].Tools) != 1 || reqs[0].Tools[0].Name != "read" {
		t.Fatalf("bad first request: system/tools missing")
	}
	if len(reqs[1].Messages) != 3 || len(results(t, reqs[1].Messages, 2)) != 2 {
		t.Fatalf("second request must carry the results\n%s", dump(reqs[1].Messages))
	}
	if len(h.obs.events) != 1 || h.obs.responses != 3 || len(h.obs.started) != 3 || len(h.obs.ended) != 3 {
		t.Fatalf("observer: %d events, %d responses, %d starts, %d ends",
			len(h.obs.events), h.obs.responses, len(h.obs.started), len(h.obs.ended))
	}
	st := h.agent.Stats()
	if st.Requests != 3 || st.Usage.InputTokens != 30 || st.Usage.OutputTokens != 15 || st.LastInputTokens != 10 {
		t.Fatalf("stats %+v", st)
	}
	// Persist after each of the three steps, with the history so far.
	if len(h.persists) != 3 || len(h.persists[0]) != 3 || len(h.persists[1]) != 5 || len(h.persists[2]) != 6 {
		t.Fatalf("persist calls: %d", len(h.persists))
	}
}

func TestModes(t *testing.T) {
	cases := []struct {
		mode      core.Mode
		risk      tools.Risk
		sensitive bool
		want      string // run, ask, refuse
	}{
		{core.ModeReadOnly, tools.RiskRead, false, "run"},
		{core.ModeReadOnly, tools.RiskRead, true, "ask"},
		{core.ModeReadOnly, tools.RiskWrite, false, "refuse"},
		{core.ModeReadOnly, tools.RiskExec, true, "refuse"},
		{core.ModeAsk, tools.RiskRead, false, "run"},
		{core.ModeAsk, tools.RiskRead, true, "ask"},
		{core.ModeAsk, tools.RiskWrite, false, "ask"},
		{core.ModeAsk, tools.RiskExec, false, "ask"},
		{core.ModeAutoEdit, tools.RiskWrite, false, "run"},
		{core.ModeAutoEdit, tools.RiskWrite, true, "ask"},
		{core.ModeAutoEdit, tools.RiskExec, false, "ask"},
		{core.ModeYolo, tools.RiskExec, false, "run"},
		{core.ModeYolo, tools.RiskWrite, false, "run"},
		{core.ModeYolo, tools.RiskRead, true, "ask"},
		{core.ModeYolo, tools.RiskExec, true, "ask"},
	}
	for _, c := range cases {
		name := string(c.mode) + "/" + c.risk.String()
		if c.sensitive {
			name += "/sensitive"
		}
		t.Run(name, func(t *testing.T) {
			tool := &fakeTool{name: "x", risk: c.risk, sensitive: c.sensitive}
			h := newHarness(t, c.mode, tool)
			h.appr.answers = []core.Approval{{Decision: core.AllowOnce}}
			h.script(toolResp(call("c1", "x", `{}`)), textResp("ok"))
			if err := h.run("go"); err != nil {
				t.Fatal(err)
			}
			hist := h.agent.History()
			checkInvariants(t, hist)
			r := results(t, hist, 2)[0]
			asked := len(h.appr.asked) == 1
			switch c.want {
			case "run":
				if asked || tool.runCount() != 1 || r.IsError {
					t.Fatalf("want run without asking: asked=%v runs=%d result=%q", asked, tool.runCount(), r.ToolOutput)
				}
			case "ask":
				if !asked || tool.runCount() != 1 {
					t.Fatalf("want ask then run: asked=%v runs=%d", asked, tool.runCount())
				}
			case "refuse":
				if asked || tool.runCount() != 0 || !r.IsError || !strings.HasPrefix(r.ToolOutput, "Refused:") {
					t.Fatalf("want refusal: asked=%v runs=%d result=%q", asked, tool.runCount(), r.ToolOutput)
				}
			}
		})
	}
}

func TestAllowSessionBySessionKey(t *testing.T) {
	gotest := &fakeTool{name: "bash", risk: tools.RiskExec, sessionKey: "bash:go test"}
	h := newHarness(t, core.ModeAsk, gotest)
	h.appr.answers = []core.Approval{{Decision: core.AllowSession}}
	h.script(
		toolResp(call("c1", "bash", `{"n":1}`)),
		toolResp(call("c2", "bash", `{"n":2}`)),
		textResp("ok"),
	)
	if err := h.run("test"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 1 || gotest.runCount() != 2 {
		t.Fatalf("asked %d times, ran %d times; want 1 and 2", len(h.appr.asked), gotest.runCount())
	}

	// Another key is still asked; denial does not run it.
	gotest.sessionKey = "bash:rm"
	h.appr.answers = []core.Approval{{Decision: core.Deny}}
	h.script(toolResp(call("c3", "bash", `{}`)), textResp("ok"))
	if err := h.run("again"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 2 || gotest.runCount() != 2 {
		t.Fatalf("other key: asked %d, ran %d", len(h.appr.asked), gotest.runCount())
	}

	// The allowance never overrides a refusal by the mode.
	gotest.sessionKey = "bash:go test"
	h.agent.SetMode(core.ModeReadOnly)
	h.script(toolResp(call("c4", "bash", `{}`)), textResp("ok"))
	if err := h.run("readonly"); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if r := results(t, hist, len(hist)-2)[0]; !strings.HasPrefix(r.ToolOutput, "Refused") || gotest.runCount() != 2 {
		t.Fatalf("readonly must refuse: %q", r.ToolOutput)
	}
}

func TestAllowSessionDefaultsToToolName(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.appr.answers = []core.Approval{{Decision: core.AllowSession}}
	h.script(toolResp(call("c1", "write", `{}`)), toolResp(call("c2", "write", `{}`)), textResp("ok"))
	if err := h.run("w"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 1 || w.runCount() != 2 {
		t.Fatalf("asked %d, ran %d", len(h.appr.asked), w.runCount())
	}
}

func TestAllowSessionNeverForSensitive(t *testing.T) {
	env := &fakeTool{name: "read", risk: tools.RiskRead, sensitive: true, sessionKey: "read"}
	h := newHarness(t, core.ModeYolo, env)
	h.appr.answers = []core.Approval{{Decision: core.AllowSession}}
	h.script(toolResp(call("c1", "read", `{}`)), toolResp(call("c2", "read", `{}`)), textResp("ok"))
	if err := h.run("read .env"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 2 || env.runCount() != 2 {
		t.Fatalf("sensitive call must be asked every time: asked %d, ran %d", len(h.appr.asked), env.runCount())
	}
	// Nor does an earlier allowance of the same key (non-sensitive) cover it.
	env.sensitive = false
	h.agent.SetMode(core.ModeAsk)
	env.risk = tools.RiskWrite
	h.script(toolResp(call("c3", "read", `{}`)), textResp("ok"))
	if err := h.run("a"); err != nil {
		t.Fatal(err)
	}
	env.sensitive = true
	h.script(toolResp(call("c4", "read", `{}`)), textResp("ok"))
	if err := h.run("b"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 4 {
		t.Fatalf("asked %d times, want 4", len(h.appr.asked))
	}
}

func TestDenyWithFeedback(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.appr.answers = []core.Approval{{Decision: core.Deny, Feedback: "use b.go instead"}}
	h.script(toolResp(call("c1", "write", `{}`)), textResp("ok"))
	if err := h.run("w"); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	r := results(t, hist, 2)[0]
	if !r.IsError || !strings.HasPrefix(r.ToolOutput, "The user denied this action.") ||
		!strings.Contains(r.ToolOutput, "use b.go instead") || w.runCount() != 0 {
		t.Fatalf("denial result %+v, runs %d", r, w.runCount())
	}
	if len(h.obs.started) != 0 || len(h.obs.ended) != 1 {
		t.Fatal("denied call must be reported to OnToolEnd only")
	}

	// Without feedback the text is exactly the denial.
	h.appr.answers = []core.Approval{{Decision: core.Deny}}
	h.script(toolResp(call("c2", "write", `{}`)), textResp("ok"))
	if err := h.run("w2"); err != nil {
		t.Fatal(err)
	}
	hist = h.agent.History()
	if r := results(t, hist, len(hist)-2)[0]; r.ToolOutput != "The user denied this action." {
		t.Fatalf("got %q", r.ToolOutput)
	}
}

func TestUnknownDecisionFailsClosed(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.appr.answers = []core.Approval{{Decision: core.Decision(42)}}
	h.script(toolResp(call("c1", "write", `{}`)), textResp("ok"))
	if err := h.run("w"); err != nil {
		t.Fatal(err)
	}
	if w.runCount() != 0 {
		t.Fatal("unknown decision must deny")
	}
}

func TestAllowedWithFeedback(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.appr.answers = []core.Approval{{Decision: core.AllowOnce, Feedback: "and add a test"}}
	h.script(toolResp(call("c1", "write", `{}`)), textResp("ok"))
	if err := h.run("w"); err != nil {
		t.Fatal(err)
	}
	r := results(t, h.agent.History(), 2)[0]
	if r.IsError || r.ToolOutput != "write ok\n\nUser note: and add a test" {
		t.Fatalf("got %+v", r)
	}
	if h.obs.ended[0].Output != r.ToolOutput {
		t.Fatal("observer must see the result sent to the model")
	}
}

func TestInvalidCalls(t *testing.T) {
	good := &fakeTool{name: "read", risk: tools.RiskRead}
	bad := &fakeTool{name: "bad", risk: tools.RiskWrite, previewErr: errors.New("path is required")}
	h := newHarness(t, core.ModeYolo, good, bad)
	raw := call("c2", "read", `{}`)
	raw.Meta = map[string]string{"raw_arguments": `{"path": "a`}
	h.script(
		toolResp(call("c1", "nope", `{}`), raw, call("c3", "bad", `{}`), call("c4", "read", `[1,2]`)),
		textResp("ok"),
	)
	if err := h.run("x"); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	rs := results(t, hist, 2)
	wants := []string{
		`unknown tool "nope". Available tools: read, bad.`,
		`were not a valid JSON object: "{\"path\": \"a"`,
		"Error: path is required",
		`were not a valid JSON object: "[1,2]"`, // normalized by cleanAssistant
	}
	for i, w := range wants {
		if !rs[i].IsError || !strings.Contains(rs[i].ToolOutput, w) {
			t.Errorf("result %d = %q, want it to contain %q", i, rs[i].ToolOutput, w)
		}
	}
	if good.runCount() != 0 || bad.runCount() != 0 || len(h.appr.asked) != 0 {
		t.Fatal("invalid calls must neither run nor ask")
	}
	// The history keeps a valid object for the malformed input.
	if in := string(hist[1].ToolCalls()[3].ToolInput); in != "{}" {
		t.Fatalf("tool input kept as %q", in)
	}
	if len(h.obs.ended) != 4 || len(h.obs.started) != 0 {
		t.Fatal("invalid calls are reported to OnToolEnd only")
	}
}

func TestToolPanicIsAnError(t *testing.T) {
	p := &fakeTool{name: "p", risk: tools.RiskRead, panicRun: true}
	h := newHarness(t, core.ModeAsk, p)
	h.script(toolResp(call("c1", "p", `{}`)), textResp("ok"))
	if err := h.run("x"); err != nil {
		t.Fatal(err)
	}
	r := results(t, h.agent.History(), 2)[0]
	if !r.IsError || !strings.Contains(r.ToolOutput, "internal error in tool p") {
		t.Fatalf("got %+v", r)
	}
}

func TestOutputTruncatedAndNeverEmpty(t *testing.T) {
	big := &fakeTool{name: "big", risk: tools.RiskRead, run: func(context.Context, json.RawMessage) tools.Result {
		return tools.Result{Output: strings.Repeat("x", tools.MaxOutput+500)}
	}}
	empty := &fakeTool{name: "empty", risk: tools.RiskRead, run: func(context.Context, json.RawMessage) tools.Result {
		return tools.Result{}
	}}
	h := newHarness(t, core.ModeAsk, big, empty)
	h.script(toolResp(call("c1", "big", `{}`), call("c2", "empty", `{}`)), textResp("ok"))
	if err := h.run("x"); err != nil {
		t.Fatal(err)
	}
	rs := results(t, h.agent.History(), 2)
	if len(rs[0].ToolOutput) > tools.MaxOutput+100 || !strings.Contains(rs[0].ToolOutput, "truncated") {
		t.Fatalf("output not truncated: %d bytes", len(rs[0].ToolOutput))
	}
	if rs[1].ToolOutput != "(no output)" {
		t.Fatalf("empty output became %q", rs[1].ToolOutput)
	}
}

func TestNoApproverDenies(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.agent.cfg.Approver = nil
	h.script(toolResp(call("c1", "write", `{}`)), textResp("ok"))
	if err := h.run("x"); err != nil {
		t.Fatal(err)
	}
	r := results(t, h.agent.History(), 2)[0]
	if w.runCount() != 0 || !r.IsError || !strings.HasPrefix(r.ToolOutput, "The user denied this action.") {
		t.Fatalf("got %+v", r)
	}
}

func TestCancelDuringStream(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead}

	t.Run("first call", func(t *testing.T) {
		h := newHarness(t, core.ModeAsk, read)
		h.script(step{hang: true, events: []llm.Event{{Type: llm.EventTextDelta, Text: "partial"}}})
		err := h.run("hello")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		hist := h.agent.History()
		checkInvariants(t, hist)
		if len(hist) != 2 || hist[1].Text() != "(interrupted)" {
			t.Fatalf("history\n%s", dump(hist))
		}
		if len(h.persists) != 1 {
			t.Fatalf("persisted %d times", len(h.persists))
		}
	})

	t.Run("after a tool step", func(t *testing.T) {
		h := newHarness(t, core.ModeAsk, read)
		h.script(toolResp(call("c1", "read", `{}`)), step{hang: true})
		if err := h.run("hello"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		hist := h.agent.History()
		checkInvariants(t, hist)
		if len(hist) != 4 || hist[3].Text() != "(interrupted)" {
			t.Fatalf("history\n%s", dump(hist))
		}

		// The next run with a fresh context continues normally.
		h.ctx = context.Background()
		h.script(textResp("hi again"))
		if err := h.run("continue"); err != nil {
			t.Fatal(err)
		}
		checkInvariants(t, h.agent.History())
	})

	t.Run("already cancelled", func(t *testing.T) {
		h := newHarness(t, core.ModeAsk, read)
		h.cancel()
		if err := h.run("x"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if len(h.agent.History()) != 0 || len(h.prov.requests()) != 0 {
			t.Fatal("a cancelled run must not touch the history")
		}
	})
}

func TestCancelDuringApproval(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	r := &fakeTool{name: "read", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, w, r)
	h.appr.hook = h.cancel // Ctrl-C at the prompt
	h.script(toolResp(call("c1", "read", `{}`), call("c2", "write", `{}`), call("c3", "read", `{}`)))
	if err := h.run("x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 4 || hist[3].Text() != "(interrupted)" {
		t.Fatalf("history\n%s", dump(hist))
	}
	rs := results(t, hist, 2)
	if rs[0].ToolOutput != "read ok" || rs[1].ToolOutput != msgCancelled || rs[2].ToolOutput != msgCancelled {
		t.Fatalf("results %+v", rs)
	}
	if w.runCount() != 0 || r.runCount() != 1 {
		t.Fatal("nothing may run after the cancel")
	}
	if len(h.persists) != 1 {
		t.Fatalf("persisted %d times", len(h.persists))
	}
}

func TestCancelDuringToolRun(t *testing.T) {
	var cancel context.CancelFunc
	slow := &fakeTool{name: "slow", risk: tools.RiskRead, run: func(ctx context.Context, _ json.RawMessage) tools.Result {
		cancel()
		<-ctx.Done()
		return tools.Result{Output: "partial output\n"}
	}}
	other := &fakeTool{name: "other", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, slow, other)
	cancel = h.cancel
	h.script(toolResp(call("c1", "slow", `{}`), call("c2", "other", `{}`)))
	if err := h.run("x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	rs := results(t, hist, 2)
	if !rs[0].IsError || rs[0].ToolOutput != "partial output\n(interrupted by the user)" {
		t.Fatalf("interrupted result %q", rs[0].ToolOutput)
	}
	if rs[1].ToolOutput != msgCancelled || other.runCount() != 0 {
		t.Fatalf("second call: %q runs=%d", rs[1].ToolOutput, other.runCount())
	}
	if hist[len(hist)-1].Text() != "(interrupted)" {
		t.Fatalf("history\n%s", dump(hist))
	}
}

func TestProviderError(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	apiErr := &llm.APIError{Provider: "fake", Status: 400, Message: "bad request"}
	h.script(step{err: apiErr})
	err := h.run("hi")
	var got *llm.APIError
	if !errors.As(err, &got) || got != apiErr {
		t.Fatalf("err = %v", err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 2 || hist[1].Text() != "(error: fake: HTTP 400: bad request)" {
		t.Fatalf("history\n%s", dump(hist))
	}
	if len(h.persists) != 1 {
		t.Fatal("error path must persist")
	}

	// A nil response without an error is also an error.
	h.script(step{})
	if err := h.run("again"); err == nil || !strings.Contains(err.Error(), "no response") {
		t.Fatalf("err = %v", err)
	}
	checkInvariants(t, h.agent.History())
}

func TestStepLimit(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, read)
	h.agent.cfg.MaxSteps = 2
	h.script(toolResp(call("c1", "read", `{}`)), toolResp(call("c2", "read", `{}`)))
	// The step limit is reported as ErrStepLimit (so -p can exit non-zero);
	// the UI prints the hint, so the agent adds no info line of its own.
	err := h.run("loop")
	if !errors.Is(err, ErrStepLimit) || !strings.Contains(err.Error(), "2 model calls") {
		t.Fatalf("step limit must return ErrStepLimit, got %v", err)
	}
	if len(h.prov.requests()) != 2 || len(h.persists) != 2 {
		t.Fatalf("requests %d persists %d", len(h.prov.requests()), len(h.persists))
	}
	if len(h.obs.infos) != 0 {
		t.Fatalf("infos %q", h.obs.infos)
	}
	checkInvariants(t, h.agent.History())
	// What was persisted is the whole history, ending with the results.
	if got := h.persists[len(h.persists)-1]; len(got) != len(h.agent.History()) || len(results(t, got, len(got)-1)) != 1 {
		t.Fatalf("persisted\n%s", dump(got))
	}

	// The next input joins the trailing tool-result message.
	h.script(textResp("done"))
	if err := h.run("go on"); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	last := hist[len(hist)-2]
	if len(results(t, hist, len(hist)-2)) != 1 || last.Text() != "go on" {
		t.Fatalf("history\n%s", dump(hist))
	}
}

func TestEmptyResponseBecomesNoContent(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	h.script(step{resp: &llm.Response{Message: llm.Message{Blocks: []llm.Block{
		{Type: llm.BlockText, Text: ""}, {Type: llm.BlockText, Text: " \n"}, {Type: llm.BlockThinking},
	}}}})
	if err := h.run("hi"); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	if len(hist) != 2 || hist[1].Role != llm.RoleAssistant || len(hist[1].Blocks) != 1 || hist[1].Text() != "(no content)" {
		t.Fatalf("history\n%s", dump(hist))
	}
}

func TestCleanAssistantFixesCallIDs(t *testing.T) {
	m := cleanAssistant(llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{
		call("", "a", `{}`),
		call("dup", "a", `{}`),
		call("dup", "a", `{}`),
		call("bad id!", "a", ``),
		{Type: llm.BlockToolResult, ToolCallID: "x"},
		{Type: llm.BlockThinking, Meta: map[string]string{"anthropic.redacted": "data"}},
	}})
	if m.Role != llm.RoleAssistant {
		t.Fatal("role not fixed")
	}
	seen := map[string]bool{}
	calls := m.ToolCalls()
	if len(calls) != 4 {
		t.Fatalf("calls %d", len(calls))
	}
	for _, c := range calls {
		if !validCallID(c.ToolCallID) || seen[c.ToolCallID] {
			t.Fatalf("bad or duplicate id %q", c.ToolCallID)
		}
		seen[c.ToolCallID] = true
		if string(c.ToolInput) != "{}" {
			t.Fatalf("input %q", c.ToolInput)
		}
	}
	if calls[1].ToolCallID != "dup" {
		t.Fatal("a valid id must be kept")
	}
	if len(m.Blocks) != 5 || m.Blocks[4].Type != llm.BlockThinking {
		t.Fatalf("blocks %+v", m.Blocks)
	}
}

func TestResetClearsHistoryStatsAndApprovals(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.agent.SetProvider(h.prov, 1000)
	h.appr.answers = []core.Approval{{Decision: core.AllowSession}}
	h.script(toolResp(call("c1", "write", `{}`)), textResp("ok"))
	if err := h.run("x"); err != nil {
		t.Fatal(err)
	}
	h.agent.Reset()
	if len(h.agent.History()) != 0 {
		t.Fatal("history not cleared")
	}
	if st := h.agent.Stats(); st.Requests != 0 || st.Usage != (llm.Usage{}) || st.LastInputTokens != 0 || st.ContextWindow != 1000 {
		t.Fatalf("stats %+v", st)
	}
	h.script(toolResp(call("c2", "write", `{}`)), textResp("ok"))
	if err := h.run("y"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 2 {
		t.Fatal("approvals must be cleared by Reset")
	}
}

func TestLoadHistoryRepairsUnansweredCalls(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	in := []llm.Message{
		llm.UserText("hi"),
		{Role: llm.RoleAssistant, Blocks: []llm.Block{call("c1", "read", `{}`), call("c2", "read", `{}`)}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolCallID: "c2", ToolOutput: "ok"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{call("c3", "read", `{}`)}},
	}
	h.agent.LoadHistory(in)
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 5 || len(in[2].Blocks) != 1 {
		t.Fatalf("history\n%s (input modified: %v)", dump(hist), len(in[2].Blocks) != 1)
	}
	h.script(textResp("ok"))
	if err := h.run("next"); err != nil {
		t.Fatal(err)
	}
	checkInvariants(t, h.agent.History())
}

func TestNoProviderAndEmptyInput(t *testing.T) {
	a := New(Config{})
	if err := a.Run(context.Background(), "hi", nil); err == nil {
		t.Fatal("want error without provider")
	}
	if err := a.Compact(context.Background(), nil); err == nil {
		t.Fatal("want error without provider")
	}
	h := newHarness(t, core.ModeAsk)
	if err := h.run("   "); err == nil {
		t.Fatal("want error for empty input")
	}
	if a.Mode() != core.ModeAsk {
		t.Fatalf("default mode %q", a.Mode())
	}
}

func TestContextTokens(t *testing.T) {
	// InputTokens already includes the cached parts (see llm.Usage use in
	// the adapters), so they must not be added again.
	u := llm.Usage{InputTokens: 115, CacheReadTokens: 100, CacheWriteTokens: 5}
	if got := contextTokens(u); got != 115 {
		t.Fatalf("contextTokens = %d", got)
	}
}
