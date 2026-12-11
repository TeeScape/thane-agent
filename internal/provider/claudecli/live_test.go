package claudecli

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// TestLive runs the real claude binary once with a one-word prompt. It
// spends Claude Code subscription quota, so it only runs with THANE_LIVE=1.
//
//	THANE_LIVE=1 go test -run TestLive -v ./internal/provider/claudecli/
func TestLive(t *testing.T) {
	if os.Getenv("THANE_LIVE") != "1" {
		t.Skip("set THANE_LIVE=1 to run (uses the logged-in claude and spends quota)")
	}
	p, err := New(llm.ProviderConfig{Name: "claude-code", Type: "claude-cli", Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var info []string
	resp, err := p.Stream(ctx, llm.Request{
		System:   "Reply with exactly one English word.",
		Messages: []llm.Message{llm.UserText("Hello")},
	}, func(e llm.Event) {
		if e.Type == llm.EventInfo {
			info = append(info, e.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(resp.Message.Text())
	t.Logf("reply %q, usage %+v, info %q", text, resp.Usage, info)
	if text == "" || resp.Usage.OutputTokens == 0 {
		t.Fatalf("empty reply or usage: %+v", resp)
	}
	// The user's own CLAUDE.md / memory files must not reach the model. A
	// reply that is not plain English letters would suggest such a file
	// (for example one asking for replies in another language) leaked in.
	for _, r := range text {
		if unicode.IsLetter(r) && r > unicode.MaxASCII {
			t.Errorf("reply %q has non-English letters: was a CLAUDE.md file loaded?", text)
			break
		}
	}
}
