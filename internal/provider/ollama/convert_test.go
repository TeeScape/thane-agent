package ollama

import (
	"encoding/json"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
)

func TestConvertMessages(t *testing.T) {
	text := func(s string) llm.Block { return llm.Block{Type: llm.BlockText, Text: s} }
	call := func(id, name, input string) llm.Block {
		return llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(input)}
	}
	result := func(id, name, out string, isErr bool) llm.Block {
		return llm.Block{Type: llm.BlockToolResult, ToolCallID: id, ToolName: name, ToolOutput: out, IsError: isErr}
	}
	user := func(b ...llm.Block) llm.Message { return llm.Message{Role: llm.RoleUser, Blocks: b} }
	asst := func(b ...llm.Block) llm.Message { return llm.Message{Role: llm.RoleAssistant, Blocks: b} }

	cases := []struct {
		name    string
		system  string
		history []llm.Message
		want    string
	}{
		{"system and user", "sys", []llm.Message{llm.UserText("hi")},
			`[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]`},
		{"blank system dropped", "  ", []llm.Message{llm.UserText("hi")},
			`[{"role":"user","content":"hi"}]`},
		{"tool round trip, results before user text",
			"", []llm.Message{
				llm.UserText("look"),
				asst(text("Checking."), call("call_1", "read_file", `{"path":"a"}`), call("call_2", "bash", `{"command":"ls"}`)),
				user(text("also this"), result("call_1", "read_file", "content", false), result("call_2", "bash", "boom", true)),
			},
			`[{"role":"user","content":"look"},` +
				`{"role":"assistant","content":"Checking.","tool_calls":[{"id":"call_1","function":{"name":"read_file","arguments":{"path":"a"}}},{"id":"call_2","function":{"name":"bash","arguments":{"command":"ls"}}}]},` +
				`{"role":"tool","content":"content","tool_name":"read_file","tool_call_id":"call_1"},` +
				`{"role":"tool","content":"Error: boom","tool_name":"bash","tool_call_id":"call_2"},` +
				`{"role":"user","content":"also this"}]`},
		{"foreign anthropic history: signed and redacted thinking dropped, ids kept, name looked up",
			"", []llm.Message{
				llm.UserText("q"),
				asst(llm.Block{Type: llm.BlockThinking, Text: "secret plan", Meta: map[string]string{"anthropic.signature": "sig"}},
					llm.Block{Type: llm.BlockThinking, Meta: map[string]string{"anthropic.redacted": "data"}},
					call("toolu_01AbC", "grep", `{"pattern":"x"}`)),
				user(result("toolu_01AbC", "", "", false)),
			},
			`[{"role":"user","content":"q"},` +
				`{"role":"assistant","content":"","tool_calls":[{"id":"toolu_01AbC","function":{"name":"grep","arguments":{"pattern":"x"}}}]},` +
				`{"role":"tool","content":"(no output)","tool_name":"grep","tool_call_id":"toolu_01AbC"}]`},
		{"foreign gemini history: meta ignored, bad arguments become {}",
			"", []llm.Message{
				llm.UserText("q"),
				asst(llm.Block{Type: llm.BlockToolCall, ToolCallID: "call_1", ToolName: "list_dir", ToolInput: nil,
					Meta: map[string]string{"gemini.thought_signature": "c2ln"}},
					call("call_2", "glob", `not json`), call("call_3", "glob", `[1,2]`)),
				user(result("call_1", "list_dir", "a/", false), result("call_2", "glob", "x", false), result("call_3", "glob", "y", false)),
			},
			`[{"role":"user","content":"q"},` +
				`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","function":{"name":"list_dir","arguments":{}}},{"id":"call_2","function":{"name":"glob","arguments":{}}},{"id":"call_3","function":{"name":"glob","arguments":{}}}]},` +
				`{"role":"tool","content":"a/","tool_name":"list_dir","tool_call_id":"call_1"},` +
				`{"role":"tool","content":"x","tool_name":"glob","tool_call_id":"call_2"},` +
				`{"role":"tool","content":"y","tool_name":"glob","tool_call_id":"call_3"}]`},
		{"own thinking is sent back",
			"", []llm.Message{
				llm.UserText("q"),
				asst(llm.Block{Type: llm.BlockThinking, Text: "hmm", Meta: map[string]string{metaThinking: "1"}}, text("A")),
			},
			`[{"role":"user","content":"q"},{"role":"assistant","content":"A","thinking":"hmm"}]`},
		{"empty texts dropped, consecutive roles merged",
			"", []llm.Message{
				llm.UserText("one"), llm.UserText(""), user(text("two"), text("  ")),
				asst(text("")), asst(text("a")), asst(text("b")),
				user(),
			},
			`[{"role":"user","content":"one\n\ntwo"},{"role":"assistant","content":"a\n\nb"}]`},
		{"interrupted assistant then user",
			"", []llm.Message{llm.UserText("do it"), asst(text("(interrupted)")), llm.UserText("again")},
			`[{"role":"user","content":"do it"},{"role":"assistant","content":"(interrupted)"},{"role":"user","content":"again"}]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := json.Marshal(convertMessages(c.system, c.history))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(got) != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestNormalizeArgs(t *testing.T) {
	cases := []struct{ in, want, raw string }{
		{``, `{}`, ``},
		{`null`, `{}`, ``},
		{` {"a":1} `, `{"a":1}`, ``},
		{`"{\"a\":1}"`, `{"a":1}`, ``},
		{`""`, `{}`, ``},
		{`"oops"`, `{}`, `oops`},
		{`[1]`, `{}`, `[1]`},
		{`{"a":`, `{}`, `{"a":`},
	}
	for _, c := range cases {
		got, raw := normalizeArgs(json.RawMessage(c.in))
		if string(got) != c.want || raw != c.raw {
			t.Errorf("normalizeArgs(%q) = %s, %q; want %s, %q", c.in, got, raw, c.want, c.raw)
		}
	}
}
