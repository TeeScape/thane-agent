package ollama

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// TestLiveToolRoundTrip talks to a real Ollama server (THANE_LIVE=1).
// OLLAMA_HOST and THANE_OLLAMA_MODEL override the server and model
// (defaults: 127.0.0.1:11434, qwen2.5:3b). CPU inference is slow, so the
// prompts are tiny and the timeout generous.
func TestLiveToolRoundTrip(t *testing.T) {
	if os.Getenv("THANE_LIVE") != "1" {
		t.Skip("set THANE_LIVE=1 to run against a local Ollama")
	}
	base := os.Getenv("OLLAMA_HOST")
	if base != "" && !strings.Contains(base, "://") {
		base = "http://" + base
	}
	model := os.Getenv("THANE_OLLAMA_MODEL")
	if model == "" {
		model = "qwen2.5:3b"
	}
	pr, err := New(llm.ProviderConfig{Name: "ollama", Type: "ollama", Model: model, BaseURL: base, ContextWindow: 4096, MaxTokens: 200})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	req := llm.Request{
		System:   "You are a terse assistant. Use tools when asked.",
		Messages: []llm.Message{llm.UserText("What is the weather in Tokyo? Call the get_weather tool.")},
		Tools:    []llm.ToolSpec{weatherTool},
	}
	var rec recorder
	resp, err := pr.Stream(ctx, req, rec.on)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) == 0 || resp.StopReason != llm.StopToolUse {
		t.Fatalf("expected a tool call, got stop=%s text=%q", resp.StopReason, resp.Message.Text())
	}
	if calls[0].ToolName != "get_weather" || !validID(calls[0].ToolCallID) {
		t.Fatalf("call = %+v", calls[0])
	}
	if len(rec.starts()) == 0 {
		t.Errorf("no EventToolCallStart")
	}
	t.Logf("call: %s %s (id %s), usage %+v", calls[0].ToolName, calls[0].ToolInput, calls[0].ToolCallID, resp.Usage)

	var results []llm.Block
	for _, c := range calls {
		results = append(results, llm.Block{Type: llm.BlockToolResult, ToolCallID: c.ToolCallID,
			ToolName: c.ToolName, ToolOutput: "Sunny, 21 C"})
	}
	req.Messages = append(req.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Blocks: results})
	rec = recorder{}
	resp, err = pr.Stream(ctx, req, rec.on)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	answer := resp.Message.Text()
	t.Logf("answer: %q, stop %s, usage %+v", answer, resp.StopReason, resp.Usage)
	if !strings.Contains(answer, "21") {
		t.Errorf("answer does not use the tool result: %q", answer)
	}
	if rec.text(llm.EventTextDelta) != answer {
		t.Errorf("streamed text %q differs from the answer %q", rec.text(llm.EventTextDelta), answer)
	}
	if resp.Usage.InputTokens == 0 || resp.Usage.OutputTokens == 0 {
		t.Errorf("usage not reported: %+v", resp.Usage)
	}
}

// TestLiveAutoPick lists the models of a real server and checks that an
// empty model resolves to one of them (no inference).
func TestLiveAutoPick(t *testing.T) {
	if os.Getenv("THANE_LIVE") != "1" {
		t.Skip("set THANE_LIVE=1 to run against a local Ollama")
	}
	base := os.Getenv("OLLAMA_HOST")
	if base != "" && !strings.Contains(base, "://") {
		base = "http://" + base
	}
	pr, err := New(llm.ProviderConfig{Name: "ollama", Type: "ollama", BaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	names, err := pr.(llm.ModelLister).ListModels(ctx)
	if err != nil || len(names) == 0 {
		t.Fatalf("ListModels = %v, %v", names, err)
	}
	m, err := pr.(*provider).ensureModel(ctx, func(llm.Event) {})
	if err != nil || m == "" || pr.Model() != m {
		t.Fatalf("ensureModel = %q, %v (Model() = %q)", m, err, pr.Model())
	}
	t.Logf("models %v, picked %s", names, m)
}
