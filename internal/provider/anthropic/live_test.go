package anthropic

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// TestLive makes two tiny real calls (a tool call and its answer). It runs
// only with THANE_LIVE=1 and ANTHROPIC_API_KEY set; it spends a little quota.
// THANE_ANTHROPIC_MODEL overrides the model.
func TestLive(t *testing.T) {
	if os.Getenv("THANE_LIVE") != "1" {
		t.Skip("set THANE_LIVE=1 to run live tests")
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("ANTHROPIC_API_KEY is not set")
	}
	pr, err := New(llm.ProviderConfig{Name: "anthropic", APIKey: key, Model: os.Getenv("THANE_ANTHROPIC_MODEL"),
		Extra: map[string]string{"effort": "low"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	tool := llm.ToolSpec{Name: "get_time", Description: "Returns the current time.",
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}
	req := llm.Request{
		System:    "You are a test. Be brief.",
		Messages:  []llm.Message{llm.UserText("Call get_time once, then answer with just the time.")},
		Tools:     []llm.ToolSpec{tool},
		MaxTokens: 2048,
	}
	resp, err := pr.Stream(ctx, req, nil)
	if err != nil {
		t.Fatal(err) // *llm.APIError messages are already redacted
	}
	calls := resp.Message.ToolCalls()
	t.Logf("first call: stop=%s blocks=%d usage=%+v", resp.StopReason, len(resp.Message.Blocks), resp.Usage)
	if len(calls) == 0 {
		t.Skip("model answered without calling the tool; nothing more to check")
	}
	req.Messages = append(req.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{
		{Type: llm.BlockToolResult, ToolCallID: calls[0].ToolCallID, ToolName: calls[0].ToolName, ToolOutput: "12:34"},
	}})
	resp, err = pr.Stream(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second call: stop=%s text=%q usage=%+v", resp.StopReason, resp.Message.Text(), resp.Usage)
}
