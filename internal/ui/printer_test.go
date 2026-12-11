package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

func text(s string) llm.Event     { return llm.Event{Type: llm.EventTextDelta, Text: s} }
func thinking(s string) llm.Event { return llm.Event{Type: llm.EventThinkingDelta, Text: s} }

func toolResp(textBefore string, name string) *llm.Response {
	return &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Type: llm.BlockText, Text: textBefore},
			{Type: llm.BlockToolCall, ToolCallID: "c1", ToolName: name, ToolInput: []byte("{}")},
		}},
		StopReason: llm.StopToolUse,
	}
}

func endResp(s string) *llm.Response {
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: s}}},
		StopReason: llm.StopEndTurn,
	}
}

func TestPrinterTextAndToolResult(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out, Err: &out})
	p.OnStreamEvent(text("Let me "))
	p.OnStreamEvent(text("look."))
	p.OnStreamEvent(llm.Event{Type: llm.EventToolCallStart, ToolName: "read_file", ToolCallID: "c1"})
	p.OnResponse(toolResp("Let me look.", "read_file"))
	call := tools.Call{ID: "c1", Name: "read_file"}
	pv := tools.Preview{Summary: "read main.go"}
	p.OnToolStart(call, pv)
	p.OnToolEnd(call, pv, tools.Result{Output: "1\n2\n3\n4\n5\n6\n"})
	p.OnStreamEvent(text("Done."))
	p.OnResponse(endResp("Done."))

	want := "Let me look.\n" +
		"● read_file read main.go\n" +
		"  1\n  2\n  3\n  4\n" +
		"  … (+2 lines)\n" +
		"Done.\n"
	if got := out.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrinterToolEndWithoutStart(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out})
	call := tools.Call{ID: "c2", Name: "bash"}
	pv := tools.Preview{Summary: "run: rm -rf build"}
	p.OnToolEnd(call, pv, tools.Result{Output: "The user denied this action.", IsError: true})
	// An invalid call has no summary.
	p.OnToolEnd(tools.Call{ID: "c3", Name: "nope"}, tools.Preview{}, tools.Result{Output: "unknown tool nope", IsError: true})
	want := "● bash run: rm -rf build\n  The user denied this action.\n" +
		"● nope\n  unknown tool nope\n"
	if got := out.String(); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestPrinterToolEndOfAnotherCall(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out})
	p.OnToolStart(tools.Call{ID: "a", Name: "glob"}, tools.Preview{Summary: "glob *.go"})
	p.OnToolEnd(tools.Call{ID: "b", Name: "grep"}, tools.Preview{Summary: "grep x"}, tools.Result{Output: ""})
	want := "● glob glob *.go\n● grep grep x\n  (no output)\n"
	if got := out.String(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestPrinterErrorIsRed(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out, Color: true})
	call := tools.Call{ID: "c", Name: "bash"}
	p.OnToolStart(call, tools.Preview{Summary: "run: false"})
	p.OnToolEnd(call, tools.Preview{}, tools.Result{Output: "boom\n[exit code 1]", IsError: true})
	got := out.String()
	for _, want := range []string{green + "●" + reset, bold + "bash" + reset, "  " + red + "boom" + reset + "\n", "  " + red + "[exit code 1]" + reset + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestPrinterTruncatedAndLongOutput(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out})
	call := tools.Call{ID: "c", Name: "read_file"}
	p.OnToolStart(call, tools.Preview{Summary: "read big.txt"})
	p.OnToolEnd(call, tools.Preview{}, tools.Result{Output: tools.Truncate(strings.Repeat("x", 50), 10)})
	p.OnToolStart(call, tools.Preview{Summary: "read wide.txt"})
	p.OnToolEnd(call, tools.Preview{}, tools.Result{Output: strings.Repeat("y", 300)})
	want := "● read_file read big.txt\n  xxxxxxxxxx\n  … [truncated 40 of 50 bytes]\n" +
		"● read_file read wide.txt\n  " + strings.Repeat("y", resultWidth) + "…\n"
	if got := out.String(); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestPrinterCleansUntrustedText(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out})
	call := tools.Call{ID: "c", Name: "read_file"}
	p.OnToolStart(call, tools.Preview{Summary: "read \x1b[8mx"})
	p.OnToolEnd(call, tools.Preview{}, tools.Result{Output: "\x1b]52;c;ZXZpbA==\x07\r\nnext\r\n"})
	want := "● read_file read ^[[8mx\n  ^[]52;c;ZXZpbA==^G\n  next\n"
	if got := out.String(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestPrinterThinking(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out})
	p.OnStreamEvent(thinking("Let me think"))
	p.OnStreamEvent(thinking(" more"))
	p.OnStreamEvent(text("Answer"))
	p.OnResponse(endResp("Answer"))
	p.OnStreamEvent(thinking("again"))
	p.OnResponse(endResp(""))
	if got, want := out.String(), "thinking…\nAnswer\nthinking…\n"; got != want {
		t.Fatalf("hidden thinking: got %q want %q", got, want)
	}

	out.Reset()
	p = NewPrinter(Options{Out: &out, ShowThinking: true})
	p.OnStreamEvent(thinking("step 1\nstep"))
	p.OnStreamEvent(thinking(" 2"))
	p.OnStreamEvent(text("Answer"))
	p.OnResponse(endResp("Answer"))
	if got, want := out.String(), "step 1\nstep 2\nAnswer\n"; got != want {
		t.Fatalf("shown thinking: got %q want %q", got, want)
	}
}

func TestPrinterInfo(t *testing.T) {
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out})
	p.OnStreamEvent(text("partial"))
	p.OnStreamEvent(llm.Event{Type: llm.EventInfo, Text: "retrying in 4s (HTTP 529)"})
	p.OnInfo("compacting the conversation\n")
	want := "partial\nretrying in 4s (HTTP 529)\ncompacting the conversation\n"
	if got := out.String(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestPrinterStatus(t *testing.T) {
	var out bytes.Buffer
	p := newPrinter(Options{Out: &out}, false)
	before := core.Stats{Requests: 1, Usage: llm.Usage{InputTokens: 1000, OutputTokens: 50}}
	after := core.Stats{Requests: 3, Usage: llm.Usage{InputTokens: 2234, OutputTokens: 350},
		LastInputTokens: 12000, ContextWindow: 200000}
	p.status(before, after)
	p.status(after, after) // no request made: nothing printed
	p.status(core.Stats{}, core.Stats{Requests: 1, LastInputTokens: 1500})
	want := "tokens 1.2k in · 300 out · context 6% of 200k\n" +
		"tokens 0 in · 0 out · context 1.5k\n"
	if got := out.String(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestNoColorEnv(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var out bytes.Buffer
	p := NewPrinter(Options{Out: &out, Color: true})
	p.OnStreamEvent(text("# Heading\n"))
	call := tools.Call{ID: "c", Name: "bash"}
	p.OnToolEnd(call, tools.Preview{Summary: "run: x"}, tools.Result{Output: "bad", IsError: true})
	if strings.Contains(out.String(), "\x1b") {
		t.Fatalf("colour despite NO_COLOR: %q", out.String())
	}

	t.Setenv("NO_COLOR", "")
	out.Reset()
	p = NewPrinter(Options{Out: &out, Color: true})
	p.OnStreamEvent(text("# Heading\n"))
	if !strings.Contains(out.String(), bold) {
		t.Fatalf("no colour with Color=true: %q", out.String())
	}
}
