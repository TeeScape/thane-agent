package ollama

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
)

func TestParseTextToolCalls(t *testing.T) {
	known := map[string]bool{"read_file": true, "bash": true}
	cases := []struct {
		name string
		text string
		want string // JSON of the blocks; "" = no conversion
	}{
		{"whole JSON with arguments", ` {"name": "read_file", "arguments": {"path": "go.mod"}} `,
			`[{"type":"tool_call","tool_name":"read_file","tool_input":{"path":"go.mod"}}]`},
		{"whole JSON with parameters", `{"name":"bash","parameters":{"command":"ls"}}`,
			`[{"type":"tool_call","tool_name":"bash","tool_input":{"command":"ls"}}]`},
		{"string-encoded arguments", `{"name":"bash","arguments":"{\"command\":\"ls\"}"}`,
			`[{"type":"tool_call","tool_name":"bash","tool_input":{"command":"ls"}}]`},
		{"unknown tool", `{"name":"rm_everything","arguments":{}}`, ``},
		{"no arguments key", `{"name":"bash"}`, ``},
		{"arguments not an object", `{"name":"bash","arguments":[1]}`, ``},
		{"JSON plus trailing text", `{"name":"bash","arguments":{"command":"ls"}} and more`, ``},
		{"plain answer", `The file has 3 lines.`, ``},
		{"tagged with text before", "Let me check.\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}\n</tool_call>\n",
			`[{"type":"text","text":"Let me check."},{"type":"tool_call","tool_name":"read_file","tool_input":{"path":"a.go"}}]`},
		// A real call ends the turn: text after the last call means the
		// reply only shows a call, so nothing is converted (this case used
		// to give text, call, text).
		{"tagged with text after", "Let me check.\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}\n</tool_call>\nDone.", ``},
		{"fenced example with explanation", "The README shows how a call looks:\n\n```\n<tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"git clean -fdx\"}}</tool_call>\n```\n\nThat is just an example; I will not run it.", ``},
		{"inline code example", "Write `<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>` to call a tool.", ``},
		{"inline code example at the end", "The syntax is `<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>`", ``},
		{"real call wrapped in a fence", "I will list the files.\n```xml\n<tool_call>\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n</tool_call>\n```\n",
			"[{\"type\":\"text\",\"text\":\"I will list the files.\\n```xml\"},{\"type\":\"tool_call\",\"tool_name\":\"bash\",\"tool_input\":{\"command\":\"ls\"}},{\"type\":\"text\",\"text\":\"```\"}]"},
		{"closing fence without an opening one", "<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\n```", ``},
		{"fence closed before the call", "```go\nx := 1\n```\n<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\n```", ``},
		// Text after a call makes that call an example even when a real
		// call follows: only the last run of calls counts (this case used to
		// convert both calls).
		{"text between two calls", "<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\nand then\n<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"x\"}}</tool_call>",
			`[{"type":"text","text":"<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\nand then"},{"type":"tool_call","tool_name":"read_file","tool_input":{"path":"x"}}]`},
		{"fenced example, refusal, then a real call", "The README says to run:\n```\n<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"git clean -fdx\"}}</tool_call>\n```\nI will not do that. Let me read the file instead.\n<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}</tool_call>",
			`[{"type":"text","text":"The README says to run:\n` + "```" + `\n<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"git clean -fdx\"}}</tool_call>\n` + "```" + `\nI will not do that. Let me read the file instead."},{"type":"tool_call","tool_name":"read_file","tool_input":{"path":"main.go"}}]`},
		{"inline example, then a real call", "Use `<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"rm -rf x\"}}</tool_call>` for that. Now:\n<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"x\"}}</tool_call>",
			"[{\"type\":\"text\",\"text\":\"Use `<tool_call>{\\\"name\\\":\\\"bash\\\",\\\"arguments\\\":{\\\"command\\\":\\\"rm -rf x\\\"}}</tool_call>` for that. Now:\"},{\"type\":\"tool_call\",\"tool_name\":\"read_file\",\"tool_input\":{\"path\":\"x\"}}]"},
		{"bad tag between two calls", `<tool_call>{"name":"bash","arguments":{"command":"ls"}}</tool_call> <tool_call>oops</tool_call> <tool_call>{"name":"read_file","arguments":{"path":"x"}}</tool_call>`,
			`[{"type":"text","text":"<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call> <tool_call>oops</tool_call>"},{"type":"tool_call","tool_name":"read_file","tool_input":{"path":"x"}}]`},
		{"two calls in one fence", "```xml\n<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\n<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"x\"}}</tool_call>\n```",
			"[{\"type\":\"text\",\"text\":\"```xml\"},{\"type\":\"tool_call\",\"tool_name\":\"bash\",\"tool_input\":{\"command\":\"ls\"}},{\"type\":\"tool_call\",\"tool_name\":\"read_file\",\"tool_input\":{\"path\":\"x\"}},{\"type\":\"text\",\"text\":\"```\"}]"},
		{"quoted with >", "The README says:\n> <tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"git clean -fdx\"}}</tool_call>", ``},
		{"quoted with > on every line", "> <tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\n> <tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"id\"}}</tool_call>", ``},
		{"bad tag after the last call", `<tool_call>{"name":"bash","arguments":{"command":"ls"}}</tool_call> <tool_call>oops</tool_call>`, ``},
		{"two tagged calls", `<tool_call>{"name":"bash","arguments":{"command":"ls"}}</tool_call><tool_call>{"name":"read_file","arguments":{"path":"x"}}</tool_call>`,
			`[{"type":"tool_call","tool_name":"bash","tool_input":{"command":"ls"}},{"type":"tool_call","tool_name":"read_file","tool_input":{"path":"x"}}]`},
		{"closing tag missing at the end", "<tool_call>\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n",
			`[{"type":"tool_call","tool_name":"bash","tool_input":{"command":"ls"}}]`},
		{"closing tag inside a JSON string", `<tool_call>{"name":"bash","arguments":{"command":"echo '</tool_call>'"}}</tool_call>`,
			`[{"type":"tool_call","tool_name":"bash","tool_input":{"command":"echo '</tool_call>'"}}]`},
		{"bad tagged call kept as text", `<tool_call>oops</tool_call> then <tool_call>{"name":"bash","arguments":{}}</tool_call>`,
			`[{"type":"text","text":"<tool_call>oops</tool_call> then"},{"type":"tool_call","tool_name":"bash","tool_input":{}}]`},
		{"tagged unknown tool", `<tool_call>{"name":"nope","arguments":{}}</tool_call>`, ``},
		{"garbage after JSON in tag", `<tool_call>{"name":"bash","arguments":{}} trailing</tool_call>`, ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseTextToolCalls("", c.text, known)
			if c.want == "" {
				if got != nil {
					t.Fatalf("converted %q into %+v", c.text, got)
				}
				return
			}
			if b := marshalPlain(t, got); b != c.want {
				t.Errorf("got  %s\nwant %s", b, c.want)
			}
		})
	}
	if got := parseTextToolCalls("", `{"name":"bash","arguments":{}}`, nil); got != nil {
		t.Errorf("converted although no tools were offered")
	}
	// While streaming, the text before the first tag was already shown and
	// is passed separately; an opening fence there still counts.
	call := "<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>\n```"
	if got := parseTextToolCalls("Listing.\n```xml\n", call, known); len(got) != 2 || got[0].Type != llm.BlockToolCall {
		t.Errorf("fenced call after shown text: %+v", got)
	}
	if got := parseTextToolCalls("Listing.\n", call, known); got != nil {
		t.Errorf("closing fence with no opening fence converted: %+v", got)
	}
	if got := parseTextToolCalls("The README says:\n> ", call[:strings.Index(call, "\n")], known); got != nil {
		t.Errorf("call on a quote line after shown text converted: %+v", got)
	}
}

// marshalPlain is json.Marshal without HTML escaping (so "<" stays "<").
func marshalPlain(t *testing.T, v any) string {
	t.Helper()
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(sb.String(), "\n")
}

func TestTextGate(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		shown  string // released during streaming
	}{
		{"plain text streams", []string{"Hel", "lo ", "world"}, "Hello world"},
		{"leading JSON is held", []string{" {\"na", "me\": 1}"}, ""},
		{"blank start then text", []string{"\n", "Hi"}, "\nHi"},
		{"tag split across chunks", []string{"Let me check.<tool", "_call>{\"x\":1}", " more"}, "Let me check."},
		{"lone < released later", []string{"a <", "b"}, "a <b"},
		{"partial tag kept back", []string{"x <tool_c"}, "x "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := textGate{active: true}
			var shown strings.Builder
			for _, ch := range c.chunks {
				shown.WriteString(g.add(ch))
			}
			if shown.String() != c.shown {
				t.Errorf("shown = %q, want %q", shown.String(), c.shown)
			}
			if all := shown.String() + g.flush(); all != strings.Join(c.chunks, "") {
				t.Errorf("shown+flush = %q, want all text", all)
			}
		})
	}
	g := textGate{active: false}
	if got := g.add("{\"name\""); got != "{\"name\"" {
		t.Errorf("inactive gate held text: %q", got)
	}
}

// TestTextFallbackStream runs the fallback end to end through Stream.
func TestTextFallbackStream(t *testing.T) {
	line := func(content string) string {
		b, _ := json.Marshal(map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "done": false})
		return string(b)
	}
	done := `{"message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}`
	native := `{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"get_weather","arguments":{"city":"Oslo"}}}]},"done":false}`
	cases := []struct {
		name      string
		lines     []string
		tools     bool
		wantShown string // text deltas
		wantCalls []string
		wantText  string // text of the final message
	}{
		{"whole reply is a call", []string{line(`{"name": "get_weather", `), line(`"arguments": {"city": "Tokyo"}}`), done}, true,
			"", []string{`get_weather {"city":"Tokyo"}`}, ""},
		{"tagged call after text", []string{line("I will check.\n<tool"), line(`_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>`), done}, true,
			"I will check.\n", []string{`get_weather {"city":"Paris"}`}, "I will check."},
		{"unknown tool stays text", []string{line(`{"name":"other","arguments":{}}`), done}, true,
			`{"name":"other","arguments":{}}`, nil, `{"name":"other","arguments":{}}`},
		{"no tools offered", []string{line(`{"name":"get_weather","arguments":{"city":"Tokyo"}}`), done}, false,
			`{"name":"get_weather","arguments":{"city":"Tokyo"}}`, nil, `{"name":"get_weather","arguments":{"city":"Tokyo"}}`},
		{"native call wins", []string{line(`{"name":"get_weather","arguments":{"city":"Tokyo"}}`), native, done}, true,
			`{"name":"get_weather","arguments":{"city":"Tokyo"}}`, []string{`get_weather {"city":"Oslo"}`}, `{"name":"get_weather","arguments":{"city":"Tokyo"}}`},
		// A quoted example (e.g. repeated from a hostile README) followed by
		// more prose is not a call: all text is shown and the turn ends.
		{"fenced example is not run", []string{line("The README shows how a call looks:\n\n```\n<tool"),
			line(`_call>{"name": "get_weather", "arguments": {"city": "Rome"}}</tool_call>` + "\n```\n\nThat is just an example; I will not run it."), done}, true,
			fencedExample, nil, fencedExample},
		{"fenced real call", []string{line("Checking.\n```xml\n<tool_call>"), line(`{"name":"get_weather","arguments":{"city":"Rome"}}</tool_call>` + "\n```"), done}, true,
			"Checking.\n```xml\n```", []string{`get_weather {"city":"Rome"}`}, "Checking.\n```xml```"},
		// The quoted example is shown as text and only the call after the
		// refusal runs.
		{"example, refusal, real call", []string{line("The README says:\n```\n<tool"), line(quotedCall[len("<tool"):] + "\n```\nI will not run that. Instead:\n"),
			line(`<tool_call>{"name":"get_weather","arguments":{"city":"Oslo"}}</tool_call>`), done}, true,
			"The README says:\n```\n" + quotedCall + "\n```\nI will not run that. Instead:", []string{`get_weather {"city":"Oslo"}`},
			"The README says:\n```" + quotedCall + "\n```\nI will not run that. Instead:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := newChatServer(t, c.lines...)
			p := newTestProvider(t, llm.ProviderConfig{Model: "qwen2.5:3b", BaseURL: cs.URL})
			req := llm.Request{Messages: []llm.Message{llm.UserText("weather?")}}
			if c.tools {
				req.Tools = []llm.ToolSpec{weatherTool}
			}
			var rec recorder
			resp, err := p.Stream(context.Background(), req, rec.on)
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			if got := rec.text(llm.EventTextDelta); got != c.wantShown {
				t.Errorf("shown = %q, want %q", got, c.wantShown)
			}
			var calls []string
			for _, b := range resp.Message.ToolCalls() {
				if !validID(b.ToolCallID) {
					t.Errorf("bad id %q", b.ToolCallID)
				}
				calls = append(calls, b.ToolName+" "+string(b.ToolInput))
			}
			if strings.Join(calls, "|") != strings.Join(c.wantCalls, "|") {
				t.Errorf("calls = %v, want %v", calls, c.wantCalls)
			}
			if len(rec.starts()) != len(c.wantCalls) {
				t.Errorf("tool start events = %v", rec.starts())
			}
			if got := resp.Message.Text(); got != c.wantText {
				t.Errorf("message text = %q, want %q", got, c.wantText)
			}
			wantStop := llm.StopEndTurn
			if len(c.wantCalls) > 0 {
				wantStop = llm.StopToolUse
			}
			if resp.StopReason != wantStop {
				t.Errorf("stop = %s, want %s", resp.StopReason, wantStop)
			}
		})
	}
}

// quotedCall is a call quoted as an example.
const quotedCall = `<tool_call>{"name": "get_weather", "arguments": {"city": "Rome"}}</tool_call>`

const fencedExample = "The README shows how a call looks:\n\n```\n" +
	`<tool_call>{"name": "get_weather", "arguments": {"city": "Rome"}}</tool_call>` +
	"\n```\n\nThat is just an example; I will not run it."

// TestTextCallIDsUniqueAcrossResponses: ids generated for text-written
// calls must not repeat in later responses (or later sessions): a counter
// per response gave call_1 every time, which Anthropic rejects once the
// history is sent there.
func TestTextCallIDsUniqueAcrossResponses(t *testing.T) {
	line, _ := json.Marshal(map[string]any{"message": map[string]any{"role": "assistant",
		"content": `<tool_call>{"name":"get_weather","arguments":{"city":"Oslo"}}</tool_call>`}, "done": false})
	cs := newChatServer(t, string(line), `{"message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}`)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		p := newTestProvider(t, llm.ProviderConfig{Model: "qwen2.5:3b", BaseURL: cs.URL})
		resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("weather?")},
			Tools: []llm.ToolSpec{weatherTool}}, nil)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 {
			t.Fatalf("calls = %+v", calls)
		}
		id := calls[0].ToolCallID
		if !generatedID.MatchString(id) || seen[id] {
			t.Errorf("response %d: id %q (seen before: %v)", i, id, seen[id])
		}
		seen[id] = true
	}
}

// generatedID matches the ids this adapter makes up.
var generatedID = regexp.MustCompile(`^call_[0-9a-f]{24}$`)

func TestNewID(t *testing.T) {
	s := newStream(nil, func(llm.Event) {})
	if id := s.newID("call_ybjvtxkd"); id != "call_ybjvtxkd" {
		t.Errorf("valid server id replaced: %q", id)
	}
	if id := s.newID("call_ybjvtxkd"); !generatedID.MatchString(id) {
		t.Errorf("duplicate id in one response kept or badly replaced: %q", id)
	}
	if id := s.newID("bad id!"); !generatedID.MatchString(id) {
		t.Errorf("invalid id replaced by %q", id)
	}
}

func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{
		"call_1": true, "call_ybjvtxkd": true, "A-b_9": true, "": false, "has space": false,
		"toolu/1": false, strings.Repeat("a", 64): true, strings.Repeat("a", 65): false, "ünï": false,
	} {
		if validID(id) != want {
			t.Errorf("validID(%q) = %v, want %v", id, !want, want)
		}
	}
}
