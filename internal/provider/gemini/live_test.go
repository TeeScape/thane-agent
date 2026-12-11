package gemini

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Live tests talk to the real API. They run only with THANE_LIVE=1 and a key
// in GEMINI_API_KEY; the model can be changed with THANE_GEMINI_MODEL
// (default gemini-flash-latest, a Gemini 3 model that enforces thought
// signatures). The key is never printed.

func liveProvider(t *testing.T) *Provider {
	t.Helper()
	if os.Getenv("THANE_LIVE") != "1" {
		t.Skip("set THANE_LIVE=1 to run live Gemini tests")
	}
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	model := os.Getenv("THANE_GEMINI_MODEL")
	if model == "" {
		model = "gemini-flash-latest"
	}
	// thinkingLevel keeps the calls quick; Gemini 2.x rejects it.
	extra := map[string]string{"thinking_level": "low"}
	if strings.HasPrefix(model, "gemini-2") {
		extra = nil
	}
	p, err := New(llm.ProviderConfig{Name: "gemini", Type: "gemini", Model: model, APIKey: key, Extra: extra})
	if err != nil {
		t.Fatal(err)
	}
	return p.(*Provider)
}

func liveStream(t *testing.T, p *Provider, req llm.Request) *llm.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	resp, err := p.Stream(ctx, req, func(e llm.Event) {
		if e.Type == llm.EventInfo {
			t.Logf("info: %s", e.Text)
		}
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	for i, b := range resp.Message.Blocks {
		_, signed := b.Meta[metaSignature]
		t.Logf("block %d: %s id=%q name=%q signed=%v text=%.80q input=%s", i, b.Type, b.ToolCallID, b.ToolName, signed, b.Text, b.ToolInput)
	}
	t.Logf("stop=%s usage=%+v", resp.StopReason, resp.Usage)
	return resp
}

var weatherTool = llm.ToolSpec{
	Name:        "get_weather",
	Description: "Current weather for one city.",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string","description":"City name"}},"required":["city"],"$schema":"http://json-schema.org/draft-07/schema#","additionalProperties":false}`),
}

func TestLiveText(t *testing.T) {
	p := liveProvider(t)
	resp := liveStream(t, p, llm.Request{
		System:   "Be brief.",
		Messages: []llm.Message{llm.UserText("Reply with the single word: pong")},
	})
	if !strings.Contains(strings.ToLower(resp.Message.Text()), "pong") || resp.StopReason != llm.StopEndTurn {
		t.Fatalf("unexpected reply %q (%s)", resp.Message.Text(), resp.StopReason)
	}
	if resp.Usage.InputTokens == 0 || resp.Usage.OutputTokens == 0 {
		t.Errorf("usage not reported: %+v", resp.Usage)
	}
}

// TestLiveToolRoundTrip checks that thought signatures are echoed in a way
// Gemini 3 accepts: call tools, send results back, get the final answer.
func TestLiveToolRoundTrip(t *testing.T) {
	p := liveProvider(t)
	req := llm.Request{
		System:   "Use the tools. Be brief.",
		Messages: []llm.Message{llm.UserText("What is the weather in Paris and in London? Call get_weather for both cities at once.")},
		Tools:    []llm.ToolSpec{weatherTool},
	}
	resp := liveStream(t, p, req)
	calls := resp.Message.ToolCalls()
	if len(calls) == 0 || resp.StopReason != llm.StopToolUse {
		t.Fatalf("expected tool calls, got %q (%s)", resp.Message.Text(), resp.StopReason)
	}
	results := llm.Message{Role: llm.RoleUser}
	for _, c := range calls {
		results.Blocks = append(results.Blocks, llm.Block{Type: llm.BlockToolResult, ToolCallID: c.ToolCallID,
			ToolName: c.ToolName, ToolOutput: "sunny, 21 C"})
	}
	req.Messages = append(req.Messages, resp.Message, results)
	resp2 := liveStream(t, p, req)
	if resp2.Message.Text() == "" {
		t.Fatalf("no final text (%s)", resp2.StopReason)
	}
}

// TestLiveForeignHistory sends a history written by another provider: an
// unsigned tool call with a foreign id, a foreign thinking block, and Meta
// keys from another namespace. Gemini must accept it.
func TestLiveForeignHistory(t *testing.T) {
	p := liveProvider(t)
	req := llm.Request{
		System: "Use the tools. Be brief.",
		Messages: []llm.Message{
			llm.UserText("What is the weather in Oslo?"),
			{Role: llm.RoleAssistant, Blocks: []llm.Block{
				{Type: llm.BlockThinking, Text: "I should call the tool.", Meta: map[string]string{"anthropic.signature": "abc"}},
				{Type: llm.BlockText, Text: "Let me check."},
				{Type: llm.BlockToolCall, ToolCallID: "toolu_01Ab-x9", ToolName: "get_weather", ToolInput: json.RawMessage(`{"city":"Oslo"}`)},
			}},
			{Role: llm.RoleUser, Blocks: []llm.Block{
				{Type: llm.BlockToolResult, ToolCallID: "toolu_01Ab-x9", ToolName: "get_weather", ToolOutput: "snow, -3 C"},
			}},
		},
		Tools: []llm.ToolSpec{weatherTool},
	}
	resp := liveStream(t, p, req)
	if resp.Message.Text() == "" && len(resp.Message.ToolCalls()) == 0 {
		t.Fatalf("empty reply (%s)", resp.StopReason)
	}
}

func TestLiveListModels(t *testing.T) {
	p := liveProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	models, err := p.ListModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d models, e.g. %v", len(models), models[:min(5, len(models))])
	if len(models) == 0 {
		t.Fatal("no models")
	}
}
