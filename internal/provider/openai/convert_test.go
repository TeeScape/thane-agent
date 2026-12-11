package openai

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
)

func text(s string) llm.Block { return llm.Block{Type: llm.BlockText, Text: s} }

func call(id, name, input string) llm.Block {
	return llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(input)}
}

func result(id, name, out string, isErr bool) llm.Block {
	return llm.Block{Type: llm.BlockToolResult, ToolCallID: id, ToolName: name, ToolOutput: out, IsError: isErr}
}

func user(b ...llm.Block) llm.Message      { return llm.Message{Role: llm.RoleUser, Blocks: b} }
func assistant(b ...llm.Block) llm.Message { return llm.Message{Role: llm.RoleAssistant, Blocks: b} }

// sameJSON compares two JSON documents ignoring formatting.
func sameJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w bytes.Buffer
	if err := json.Indent(&g, got, "", "  "); err != nil {
		t.Fatalf("got invalid JSON %s: %v", got, err)
	}
	if err := json.Indent(&w, []byte(want), "", "  "); err != nil {
		t.Fatalf("bad test JSON %s: %v", want, err)
	}
	if g.String() != w.String() {
		t.Errorf("JSON mismatch\n got: %s\nwant: %s", g.String(), w.String())
	}
}

func TestConvertMessages(t *testing.T) {
	longID := "toolu_" + strings.Repeat("x", 50) // 56 chars: fine for thane, too long for OpenAI
	mapped := wireID(longID)

	tests := []struct {
		name    string
		role    string
		system  string
		history []llm.Message
		want    string
	}{
		{
			name:    "system then user",
			system:  "be brief",
			history: []llm.Message{llm.UserText("hi")},
			want:    `[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]`,
		},
		{
			name:    "developer role",
			role:    "developer",
			system:  "rules",
			history: []llm.Message{llm.UserText("hi")},
			want:    `[{"role":"developer","content":"rules"},{"role":"user","content":"hi"}]`,
		},
		{
			name:    "blank system prompt is not sent",
			system:  "  \n",
			history: []llm.Message{llm.UserText("hi")},
			want:    `[{"role":"user","content":"hi"}]`,
		},
		{
			name: "assistant tool calls with null content, results before user text",
			history: []llm.Message{
				llm.UserText("read two files"),
				assistant(call("call_1", "read_file", `{ "path": "a.go" }`), call("call_2", "read_file", `{"path":"b.go"}`)),
				user(text("also check c"), result("call_1", "read_file", "package a", false), result("call_2", "read_file", "no such file", true)),
			},
			want: `[
				{"role":"user","content":"read two files"},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}},
					{"id":"call_2","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"b.go\"}"}}]},
				{"role":"tool","content":"package a","tool_call_id":"call_1"},
				{"role":"tool","content":"Error: no such file","tool_call_id":"call_2"},
				{"role":"user","content":"also check c"}]`,
		},
		{
			name: "assistant text with a tool call; empty and invalid inputs become {}",
			history: []llm.Message{
				llm.UserText("go"),
				assistant(text("Looking."), call("a", "list_dir", ``), call("b", "glob", `not json`)),
				user(result("a", "list_dir", "", false), result("b", "glob", "error: bad pattern", true)),
			},
			want: `[
				{"role":"user","content":"go"},
				{"role":"assistant","content":"Looking.","tool_calls":[
					{"id":"a","type":"function","function":{"name":"list_dir","arguments":"{}"}},
					{"id":"b","type":"function","function":{"name":"glob","arguments":"{}"}}]},
				{"role":"tool","content":"(no output)","tool_call_id":"a"},
				{"role":"tool","content":"error: bad pattern","tool_call_id":"b"}]`,
		},
		{
			name: "foreign thinking dropped; thinking-only message vanishes and users merge",
			history: []llm.Message{
				llm.UserText("first"),
				assistant(llm.Block{Type: llm.BlockThinking, Text: "hmm", Meta: map[string]string{"anthropic.signature": "sig"}}),
				llm.UserText("second"),
				assistant(llm.Block{Type: llm.BlockThinking, Text: "plan"}, text("done"),
					llm.Block{Type: llm.BlockText, Text: "", Meta: map[string]string{"gemini.thought_signature": "x"}}),
			},
			want: `[
				{"role":"user","content":"first\n\nsecond"},
				{"role":"assistant","content":"done"}]`,
		},
		{
			name: "foreign tool ids: long id mapped the same way on call and result",
			history: []llm.Message{
				llm.UserText("x"),
				assistant(call(longID, "bash", `{"command":"ls"}`)),
				user(result(longID, "bash", "a\nb", false)),
			},
			want: `[
				{"role":"user","content":"x"},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"` + mapped + `","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},
				{"role":"tool","content":"a\nb","tool_call_id":"` + mapped + `"}]`,
		},
		{
			name: "consecutive assistants merge; blank text and misplaced blocks dropped",
			history: []llm.Message{
				llm.UserText("q"),
				assistant(text("part one")),
				assistant(text("  "), text("part two"), result("z", "x", "misplaced", false)),
				user(call("y", "x", `{}`), text("next")),
			},
			want: `[
				{"role":"user","content":"q"},
				{"role":"assistant","content":"part one\n\npart two"},
				{"role":"user","content":"next"}]`,
		},
		{
			name: "user text and a following results-only message merge with results first",
			history: []llm.Message{
				assistant(call("c1", "bash", `{"command":"pwd"}`)),
				llm.UserText("(interrupted)"),
				user(result("c1", "bash", "cancelled", true)),
			},
			want: `[
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"pwd\"}"}}]},
				{"role":"tool","content":"Error: cancelled","tool_call_id":"c1"},
				{"role":"user","content":"(interrupted)"}]`,
		},
		{
			name:    "empty history is an empty list, not null",
			history: nil,
			want:    `[]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := tt.role
			if role == "" {
				role = "system"
			}
			// Keep a copy to prove the caller's history is not modified.
			before, _ := json.Marshal(tt.history)
			got, err := json.Marshal(convertMessages(role, originOf("https://api.example.test/v1", "m"), tt.system, tt.history))
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got, tt.want)
			after, _ := json.Marshal(tt.history)
			if !bytes.Equal(before, after) {
				t.Errorf("history was modified:\n%s\n%s", before, after)
			}
		})
	}
}

func TestWireID(t *testing.T) {
	valid := regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	for _, id := range []string{"call_abc", "toolu_01A09q90qw90lq917835lq9", strings.Repeat("a", 40)} {
		if got := wireID(id); got != id {
			t.Errorf("wireID(%q) = %q, want unchanged", id, got)
		}
	}
	for _, id := range []string{strings.Repeat("a", 41), "has space", "dot.id", "", "ünï"} {
		got := wireID(id)
		if !valid.MatchString(got) {
			t.Errorf("wireID(%q) = %q, not a valid OpenAI id", id, got)
		}
		if again := wireID(id); again != got {
			t.Errorf("wireID(%q) not stable: %q vs %q", id, got, again)
		}
	}
	if wireID(strings.Repeat("a", 41)) == wireID(strings.Repeat("b", 41)) {
		t.Error("different ids mapped to the same stand-in")
	}
}

func TestBuildRequest(t *testing.T) {
	tools := []llm.ToolSpec{
		{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
		{Name: "noargs", Description: "", Parameters: nil},
	}
	tests := []struct {
		name  string
		cfg   llm.ProviderConfig
		req   llm.Request
		want  string
		check func(t *testing.T, raw map[string]json.RawMessage)
	}{
		{
			name: "defaults",
			cfg:  llm.ProviderConfig{},
			req:  llm.Request{Messages: []llm.Message{llm.UserText("hi")}},
			want: `{"model":"` + DefaultModel + `","messages":[{"role":"user","content":"hi"}],
				"stream":true,"stream_options":{"include_usage":true}}`,
		},
		{
			name: "tools, max_completion_tokens from config, reasoning effort",
			cfg: llm.ProviderConfig{Model: "gpt-x", MaxTokens: 1000,
				Extra: map[string]string{"reasoning_effort": "high"}},
			req: llm.Request{Messages: []llm.Message{llm.UserText("hi")}, Tools: tools},
			want: `{"model":"gpt-x","messages":[{"role":"user","content":"hi"}],
				"tools":[
					{"type":"function","function":{"name":"read_file","description":"Read a file",
						"parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}},
					{"type":"function","function":{"name":"noargs","parameters":{"type":"object","properties":{}}}}],
				"stream":true,"stream_options":{"include_usage":true},
				"max_completion_tokens":1000,"reasoning_effort":"high"}`,
		},
		{
			name: "request max tokens wins, legacy max_tokens field",
			cfg: llm.ProviderConfig{Model: "local", MaxTokens: 1000,
				Extra: map[string]string{"max_tokens_field": "max_tokens"}},
			req: llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 50},
			want: `{"model":"local","messages":[{"role":"user","content":"hi"}],
				"stream":true,"stream_options":{"include_usage":true},"max_tokens":50}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(p.(*provider).buildRequest(tt.req))
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got, tt.want)
		})
	}
}

func TestParseObject(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"", "{}", true},
		{"  ", "{}", true},
		{`{ "a" : 1 }`, `{"a":1}`, true},
		{`{"a":`, "", false},
		{`[1]`, "", false},
		{`null`, "", false},
		{`"str"`, "", false},
		{`{}{}`, "", false},
	}
	for _, tt := range tests {
		got, ok := parseObject(tt.in)
		if ok != tt.ok || string(got) != tt.want {
			t.Errorf("parseObject(%q) = %q, %v; want %q, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

// DeepSeek-style servers in thinking mode reject a tool-calling history
// whose assistant turns lack their reasoning_content, so it is echoed back,
// but only to the endpoint that produced it (finding E1).
func TestConvertReasoningEcho(t *testing.T) {
	here := originOf("https://api.deepseek.test", "deepseek-reasoner")
	there := originOf("https://api.openai.com/v1", "deepseek-reasoner")
	// One gateway base URL, another model (another upstream behind it).
	otherModel := originOf("https://api.deepseek.test", "gpt-test")
	rc := func(text, origin string) llm.Block {
		return llm.Block{Type: llm.BlockThinking, Text: text, Meta: map[string]string{metaReasoningOrigin: origin}}
	}
	tests := []struct {
		name    string
		origin  string
		history []llm.Message
		want    string
	}{
		{
			name:   "same endpoint: reasoning echoed untrimmed beside the tool call",
			origin: here,
			history: []llm.Message{
				llm.UserText("read it"),
				assistant(rc("I should read it.\n", here), call("c1", "read_file", `{"path":"a"}`)),
				user(result("c1", "read_file", "x", false)),
			},
			want: `[
				{"role":"user","content":"read it"},
				{"role":"assistant","content":null,"reasoning_content":"I should read it.\n","tool_calls":[
					{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}}]},
				{"role":"tool","content":"x","tool_call_id":"c1"}]`,
		},
		{
			name:   "merged assistant messages join their reasoning in order",
			origin: here,
			history: []llm.Message{
				llm.UserText("q"),
				assistant(rc("one ", here), text("A")),
				assistant(text("B"), rc("two", here)),
			},
			want: `[
				{"role":"user","content":"q"},
				{"role":"assistant","content":"A\n\nB","reasoning_content":"one two"}]`,
		},
		{
			name:   "another endpoint (provider switch or resume): never echoed",
			origin: there,
			history: []llm.Message{
				llm.UserText("q"),
				assistant(rc("secret plan", here), text("A")),
			},
			want: `[{"role":"user","content":"q"},{"role":"assistant","content":"A"}]`,
		},
		{
			name:   "same base URL, another model (e.g. a gateway's other upstream): never echoed",
			origin: otherModel,
			history: []llm.Message{
				llm.UserText("q"),
				assistant(rc("secret plan", here), text("A")),
			},
			want: `[{"role":"user","content":"q"},{"role":"assistant","content":"A"}]`,
		},
		{
			name:   "unmarked, OpenRouter-style and Anthropic thinking: never echoed",
			origin: here,
			history: []llm.Message{
				llm.UserText("q"),
				assistant(llm.Block{Type: llm.BlockThinking, Text: "plain"},
					llm.Block{Type: llm.BlockThinking, Text: "signed", Meta: map[string]string{"anthropic.signature": "s"}},
					llm.Block{Type: llm.BlockThinking, Text: "blank origin", Meta: map[string]string{metaReasoningOrigin: ""}},
					text("A")),
			},
			want: `[{"role":"user","content":"q"},{"role":"assistant","content":"A"}]`,
		},
		{
			name:   "reasoning alone does not keep a message; reasoning in a user message is dropped",
			origin: here,
			history: []llm.Message{
				llm.UserText("q"),
				assistant(rc("only thinking", here)),
				user(rc("misplaced", here), text("again")),
			},
			want: `[{"role":"user","content":"q\n\nagain"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(convertMessages("system", tt.origin, "", tt.history))
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, got, tt.want)
		})
	}
}
