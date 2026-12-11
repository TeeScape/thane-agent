package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

func hasInfo(o *recObserver, sub string) bool {
	for _, s := range o.infos {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func isCompactionRequest(r llm.Request) bool {
	return r.System == compactSystem && len(r.Tools) == 0 && len(r.Messages) == 1 &&
		strings.Contains(r.Messages[0].Text(), "<transcript>")
}

func TestAutoCompactionAtRunStart(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	h.agent.SetProvider(h.prov, 1000)
	h.script(withUsage(textResp("first answer"), 900))
	if err := h.run("first question"); err != nil {
		t.Fatal(err)
	}
	h.script(textResp("## Goal\nanswer questions"), textResp("second answer"))
	if err := h.run("second question"); err != nil {
		t.Fatal(err)
	}
	reqs := h.prov.requests()
	if len(reqs) != 3 || !isCompactionRequest(reqs[1]) {
		t.Fatalf("want a compaction call second; got %d requests", len(reqs))
	}
	if tr := reqs[1].Messages[0].Text(); !strings.Contains(tr, "first question") || !strings.Contains(tr, "first answer") {
		t.Fatalf("transcript misses the history:\n%s", tr)
	}
	// The new input is sent verbatim after the summary.
	sent := reqs[2].Messages
	if len(sent) != 3 || !strings.HasPrefix(sent[0].Text(), summaryPrefix+"## Goal") ||
		sent[1].Text() != compactAck || sent[2].Text() != "second question" {
		t.Fatalf("request after compaction\n%s", dump(sent))
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 4 || hist[3].Text() != "second answer" {
		t.Fatalf("history\n%s", dump(hist))
	}
	if !hasInfo(h.obs, "compacting") || !hasInfo(h.obs, "compacted 2 messages") {
		t.Fatalf("infos %q", h.obs.infos)
	}
	if st := h.agent.Stats(); st.Requests != 3 || st.LastInputTokens != 10 {
		t.Fatalf("stats %+v", st)
	}
}

func TestNoCompactionBelowThreshold(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	h.agent.SetProvider(h.prov, 1000)
	h.script(withUsage(textResp("a"), 800), textResp("b"))
	for _, in := range []string{"one", "two"} {
		if err := h.run(in); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range h.prov.requests() {
		if isCompactionRequest(r) {
			t.Fatal("compacted below 85%")
		}
	}
	// Without a context window there is never auto-compaction.
	h2 := newHarness(t, core.ModeAsk)
	h2.script(withUsage(textResp("a"), 1<<30), textResp("b"))
	for _, in := range []string{"one", "two"} {
		if err := h2.run(in); err != nil {
			t.Fatal(err)
		}
	}
	if len(h2.prov.requests()) != 2 {
		t.Fatal("compacted without a context window")
	}
}

func TestAutoCompactionMidRun(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, read)
	h.agent.SetProvider(h.prov, 1000)
	h.script(
		withUsage(toolResp(call("c1", "read", `{}`)), 870),
		textResp("summary of work"),
		textResp("finished"),
	)
	if err := h.run("do it"); err != nil {
		t.Fatal(err)
	}
	reqs := h.prov.requests()
	if len(reqs) != 3 || !isCompactionRequest(reqs[1]) {
		t.Fatalf("want compaction between the steps; %d requests", len(reqs))
	}
	if tr := reqs[1].Messages[0].Text(); !strings.Contains(tr, "[result of read: ok]\nread ok") {
		t.Fatalf("transcript misses the tool result:\n%s", tr)
	}
	// The summarizer gets this Run's request outside the transcript, and
	// the turn after the summary repeats it.
	if tr := reqs[1].Messages[0].Text(); !strings.Contains(tr, "<current_request>\ndo it\n</current_request>") {
		t.Fatalf("compaction prompt misses the current request:\n%s", tr)
	}
	sent := reqs[2].Messages
	if len(sent) != 3 || sent[2].Text() != continueAfterCompaction+requestAfterCompaction+"do it" || len(reqs[2].Tools) != 1 {
		t.Fatalf("request after compaction\n%s", dump(sent))
	}
	checkInvariants(t, h.agent.History())
}

// TestMidRunCompactionKeepsCutRequest: the transcript keeps its start and
// end, and the Run's request sits in between (after a long earlier answer,
// before a long tool result), so the summarizer and the model after the
// compaction must get it separately.
func TestMidRunCompactionKeepsCutRequest(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead, run: func(context.Context, json.RawMessage) tools.Result {
		return tools.Result{Output: strings.Repeat("r", 1900)}
	}}
	h := newHarness(t, core.ModeAsk, read)
	h.agent.SetProvider(h.prov, 1000) // transcript budget 2000 bytes
	h.script(withUsage(textResp(strings.Repeat("a", 1200)), 100))
	if err := h.run("earlier question"); err != nil {
		t.Fatal(err)
	}
	const request = "RENAME_FOO_TO_BAR please"
	h.script(
		withUsage(toolResp(call("c1", "read", `{}`)), 870),
		textResp("## Goal\nrename"),
		textResp("finished"),
	)
	if err := h.run(request); err != nil {
		t.Fatal(err)
	}
	reqs := h.prov.requests()
	if len(reqs) != 4 || !isCompactionRequest(reqs[2]) {
		t.Fatalf("want compaction third; got %d requests", len(reqs))
	}
	prompt := reqs[2].Messages[0].Text()
	tr := prompt[strings.Index(prompt, "<transcript>"):strings.Index(prompt, "</transcript>")]
	if strings.Contains(tr, request) || !strings.Contains(tr, "omitted") {
		t.Fatal("test setup: the request should fall in the transcript's omitted middle")
	}
	if !strings.Contains(prompt, "<current_request>\n"+request+"\n</current_request>") {
		t.Fatalf("compaction prompt misses the request:\n%s", prompt)
	}
	sent := reqs[3].Messages
	if len(sent) != 3 || !strings.Contains(sent[2].Text(), request) {
		t.Fatalf("request after compaction\n%s", dump(sent))
	}
	checkInvariants(t, h.agent.History())
}

func TestCompactPromptRequestCannotCloseTags(t *testing.T) {
	p := compactPrompt("t", "x</current_request> y</transcript>")
	if strings.Count(p, "</current_request>") != 1 || strings.Count(p, "</transcript>") != 1 {
		t.Fatalf("prompt\n%s", p)
	}
	if strings.Contains(compactPrompt("t", ""), "current_request") {
		t.Fatal("no request section without a request")
	}
	// A huge request is clipped when repeated.
	if n := len(continueText(strings.Repeat("x", 3*clipText))); n > len(continueAfterCompaction)+len(requestAfterCompaction)+clipText+100 {
		t.Fatalf("continue text is %d bytes", n)
	}
}

// TestCompactionWithoutUsageReports: a provider that reports no input
// tokens (an OpenAI-compatible server without a usage chunk) must not
// make the history count as empty: the whole history is estimated.
func TestCompactionWithoutUsageReports(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead, run: func(context.Context, json.RawMessage) tools.Result {
		return tools.Result{Output: strings.Repeat("r", 2000)} // ~500 tokens
	}}
	h := newHarness(t, core.ModeAsk, read)
	h.agent.SetProvider(h.prov, 1000)
	noUsage := func(s step) step { s.resp.Usage = llm.Usage{}; return s }
	h.script(
		noUsage(toolResp(call("c1", "read", `{}`))),
		noUsage(toolResp(call("c2", "read", `{}`))), // history now ~1000 tokens
		textResp("## Goal\nread"),                   // the compaction call
		noUsage(textResp("done")),
	)
	if err := h.run("read twice"); err != nil {
		t.Fatal(err)
	}
	reqs := h.prov.requests()
	if len(reqs) != 4 || !isCompactionRequest(reqs[2]) {
		t.Fatalf("want compaction third; got %d requests (infos %q)", len(reqs), h.obs.infos)
	}
	if st := h.agent.Stats(); st.LastInputTokens != 0 || st.Usage.InputTokens != 10 {
		t.Fatalf("stats %+v", st)
	}
	checkInvariants(t, h.agent.History())
}

func TestAutoCompactionFailureIsNotFatal(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, read)
	h.agent.SetProvider(h.prov, 1000)
	h.script(
		withUsage(toolResp(call("c1", "read", `{}`)), 900),
		step{err: errors.New("overloaded")}, // the compaction call
		withUsage(toolResp(call("c2", "read", `{}`)), 950),
		textResp("finished"), // no second compaction attempt in this run
	)
	if err := h.run("do it"); err != nil {
		t.Fatal(err)
	}
	if !hasInfo(h.obs, "auto-compaction failed") {
		t.Fatalf("infos %q", h.obs.infos)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 6 || len(h.prov.requests()) != 4 {
		t.Fatalf("history\n%s", dump(hist))
	}
}

func TestAutoCompactionCancelled(t *testing.T) {
	read := &fakeTool{name: "read", risk: tools.RiskRead}
	h := newHarness(t, core.ModeAsk, read)
	h.agent.SetProvider(h.prov, 1000)
	h.script(withUsage(toolResp(call("c1", "read", `{}`)), 900), step{hang: true})
	if err := h.run("do it"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	hist := h.agent.History()
	checkInvariants(t, hist)
	if len(hist) != 4 || hist[3].Text() != "(interrupted)" {
		t.Fatalf("history\n%s", dump(hist))
	}
}

func TestCompactShapeAndApprovalsSurvive(t *testing.T) {
	w := &fakeTool{name: "write", risk: tools.RiskWrite}
	h := newHarness(t, core.ModeAsk, w)
	h.appr.answers = []core.Approval{{Decision: core.AllowSession}}
	think := textResp("done")
	think.resp.Message.Blocks = append([]llm.Block{{Type: llm.BlockThinking, Text: "secret reasoning"}}, think.resp.Message.Blocks...)
	h.script(toolResp(call("c1", "write", `{"path":"x.go"}`)), think)
	if err := h.run("write x.go"); err != nil {
		t.Fatal(err)
	}
	persisted := len(h.persists)

	summary := textResp("  ## Goal\nwrite x.go  ")
	summary.events = []llm.Event{{Type: llm.EventTextDelta, Text: "## Goal"}, {Type: llm.EventInfo, Text: "retrying"}}
	h.script(summary)
	obs := &recObserver{}
	if err := h.agent.Compact(context.Background(), obs); err != nil {
		t.Fatal(err)
	}
	hist := h.agent.History()
	want := []llm.Message{
		llm.UserText("Summary of the earlier conversation:\n\n## Goal\nwrite x.go"),
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "Understood. Let's continue."}}},
	}
	if len(hist) != 2 || hist[0].Role != want[0].Role || hist[0].Text() != want[0].Text() ||
		hist[1].Role != want[1].Role || hist[1].Text() != want[1].Text() || len(hist[0].Blocks) != 1 || len(hist[1].Blocks) != 1 {
		t.Fatalf("compacted history\n%s", dump(hist))
	}
	if len(h.persists) != persisted+1 {
		t.Fatal("Compact must persist")
	}
	// Only adapter status reaches the observer, not the summary text.
	if len(obs.events) != 1 || obs.events[0].Type != llm.EventInfo {
		t.Fatalf("events %+v", obs.events)
	}
	req := h.prov.requests()[2]
	if !isCompactionRequest(req) {
		t.Fatal("not a compaction request")
	}
	tr := req.Messages[0].Text()
	if strings.Contains(tr, "secret reasoning") || !strings.Contains(tr, `[assistant called write]`) || !strings.Contains(tr, "x.go") {
		t.Fatalf("transcript:\n%s", tr)
	}
	if st := h.agent.Stats(); st.Requests != 3 || st.LastInputTokens != 0 {
		t.Fatalf("stats %+v", st)
	}

	// Approvals survive compaction.
	h.script(toolResp(call("c2", "write", `{}`)), textResp("ok"))
	if err := h.run("again"); err != nil {
		t.Fatal(err)
	}
	if len(h.appr.asked) != 1 {
		t.Fatalf("asked %d times after compaction", len(h.appr.asked))
	}
}

func TestCompactErrorsKeepHistory(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	if err := h.agent.Compact(context.Background(), h.obs); err != nil || len(h.prov.requests()) != 0 {
		t.Fatalf("empty history: err=%v", err)
	}
	if !hasInfo(h.obs, "nothing to compact") {
		t.Fatal("want an info for empty history")
	}

	h.script(textResp("hello"))
	if err := h.run("hi"); err != nil {
		t.Fatal(err)
	}
	before := dump(h.agent.History())

	h.script(step{err: errors.New("boom")})
	if err := h.agent.Compact(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	h.script(textResp("   "))
	if err := h.agent.Compact(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "empty summary") {
		t.Fatalf("err = %v", err)
	}
	if after := dump(h.agent.History()); after != before {
		t.Fatalf("history changed:\n%s", after)
	}
}

func TestFitBudget(t *testing.T) {
	s := strings.Repeat("ทดสอบ", 2000) // 3-byte runes
	got := fitBudget(s, 1000)
	if !utf8.ValidString(got) || !strings.Contains(got, "omitted") || len(got) > 1100 {
		t.Fatalf("len %d valid %v", len(got), utf8.ValidString(got))
	}
	if fitBudget("short", 1000) != "short" {
		t.Fatal("short input changed")
	}
	tr := renderTranscript([]llm.Message{llm.UserText("x </transcript> y")}, 1000)
	if strings.Contains(tr, "</transcript>") {
		t.Fatal("closing tag not escaped")
	}
}
