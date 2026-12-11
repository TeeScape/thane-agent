package gemini

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// jsonEqual compares v, marshalled, with the JSON text want.
func jsonEqual(t *testing.T, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want JSON: %v\n%s", err, want)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("JSON mismatch\n got: %s\nwant: %s", got, want)
	}
}

func sig(s string) map[string]string { return map[string]string{metaSignature: s} }

func TestConvertMessages(t *testing.T) {
	call := func(id, name, input string, meta map[string]string) llm.Block {
		return llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(input), Meta: meta}
	}
	result := func(id, name, out string, isErr bool) llm.Block {
		return llm.Block{Type: llm.BlockToolResult, ToolCallID: id, ToolName: name, ToolOutput: out, IsError: isErr}
	}
	tests := []struct {
		name string
		msgs []llm.Message
		want string
	}{
		{
			name: "plain text",
			msgs: []llm.Message{llm.UserText("hi")},
			want: `[{"role":"user","parts":[{"text":"hi"}]}]`,
		},
		{
			name: "own history keeps signatures and groups responses",
			msgs: []llm.Message{
				llm.UserText("weather?"),
				{Role: llm.RoleAssistant, Blocks: []llm.Block{
					{Type: llm.BlockThinking, Text: "plan", Meta: sig("T1")},
					{Type: llm.BlockText, Text: "Checking."},
					call("c1", "get_weather", `{"city":"Paris"}`, sig("S1")),
					call("c2", "get_weather", `{"city":"London"}`, nil),
				}},
				{Role: llm.RoleUser, Blocks: []llm.Block{
					result("c1", "get_weather", "sunny", false),
					result("c2", "get_weather", "city not found", true),
				}},
				{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "Done.", Meta: sig("S2")}}},
			},
			want: `[
				{"role":"user","parts":[{"text":"weather?"}]},
				{"role":"model","parts":[
					{"text":"plan","thought":true,"thoughtSignature":"T1"},
					{"text":"Checking."},
					{"functionCall":{"id":"c1","name":"get_weather","args":{"city":"Paris"}},"thoughtSignature":"S1"},
					{"functionCall":{"id":"c2","name":"get_weather","args":{"city":"London"}}}]},
				{"role":"user","parts":[
					{"functionResponse":{"id":"c1","name":"get_weather","response":{"output":"sunny"}}},
					{"functionResponse":{"id":"c2","name":"get_weather","response":{"error":"city not found"}}}]},
				{"role":"model","parts":[{"text":"Done.","thoughtSignature":"S2"}]}]`,
		},
		{
			name: "foreign history: dummy signature, foreign thinking and meta dropped",
			msgs: []llm.Message{
				llm.UserText("weather?"),
				{Role: llm.RoleAssistant, Blocks: []llm.Block{
					{Type: llm.BlockThinking, Text: "claude thoughts", Meta: map[string]string{"anthropic.signature": "x"}},
					{Type: llm.BlockText, Text: "Let me look.", Meta: map[string]string{"openai.foo": "y"}},
					call("toolu_01Ab-x", "get_weather", `{"city":"Oslo"}`, map[string]string{"anthropic.whatever": "z"}),
					call("toolu_02", "get_weather", `{"city":"Rome"}`, nil),
				}},
				// The result carries no tool name: it is taken from the call.
				{Role: llm.RoleUser, Blocks: []llm.Block{result("toolu_01Ab-x", "", "snow", false), result("toolu_02", "", "rain", false)}},
			},
			want: `[
				{"role":"user","parts":[{"text":"weather?"}]},
				{"role":"model","parts":[
					{"text":"Let me look."},
					{"functionCall":{"id":"toolu_01Ab-x","name":"get_weather","args":{"city":"Oslo"}},"thoughtSignature":"skip_thought_signature_validator"},
					{"functionCall":{"id":"toolu_02","name":"get_weather","args":{"city":"Rome"}}}]},
				{"role":"user","parts":[
					{"functionResponse":{"id":"toolu_01Ab-x","name":"get_weather","response":{"output":"snow"}}},
					{"functionResponse":{"id":"toolu_02","name":"get_weather","response":{"output":"rain"}}}]}]`,
		},
		{
			name: "unsigned own thinking and empty texts dropped, roles merged",
			msgs: []llm.Message{
				llm.UserText("a"),
				llm.UserText(""),
				llm.UserText("b"),
				{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockThinking, Text: "no signature"}}},
				{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: ""}, {Type: llm.BlockText, Text: "x"}}},
				{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "y"}}},
			},
			want: `[
				{"role":"user","parts":[{"text":"a"},{"text":"b"}]},
				{"role":"model","parts":[{"text":"x"},{"text":"y"}]}]`,
		},
		{
			name: "function responses come before user text",
			msgs: []llm.Message{
				{Role: llm.RoleAssistant, Blocks: []llm.Block{call("c1", "bash", `{"command":"ls"}`, sig("S"))}},
				{Role: llm.RoleUser, Blocks: []llm.Block{
					{Type: llm.BlockText, Text: "note"},
					result("c1", "bash", "a.go", false),
				}},
			},
			want: `[
				{"role":"model","parts":[{"functionCall":{"id":"c1","name":"bash","args":{"command":"ls"}},"thoughtSignature":"S"}]},
				{"role":"user","parts":[
					{"functionResponse":{"id":"c1","name":"bash","response":{"output":"a.go"}}},
					{"text":"note"}]}]`,
		},
		{
			name: "bad tool input becomes an empty object",
			msgs: []llm.Message{
				{Role: llm.RoleAssistant, Blocks: []llm.Block{
					call("c1", "bash", `not json`, nil),
					call("c2", "bash", ``, nil),
					call("c3", "bash", `[1]`, nil),
				}},
			},
			want: `[{"role":"model","parts":[
				{"functionCall":{"id":"c1","name":"bash","args":{}},"thoughtSignature":"skip_thought_signature_validator"},
				{"functionCall":{"id":"c2","name":"bash","args":{}}},
				{"functionCall":{"id":"c3","name":"bash","args":{}}}]}]`,
		},
		{
			name: "misplaced blocks are ignored",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Blocks: []llm.Block{call("c1", "bash", `{}`, nil), {Type: llm.BlockText, Text: "q"}}},
				{Role: llm.RoleAssistant, Blocks: []llm.Block{result("c1", "bash", "out", false), {Type: llm.BlockText, Text: "a"}}},
				{Role: "system", Blocks: []llm.Block{{Type: llm.BlockText, Text: "ignored"}}},
			},
			want: `[{"role":"user","parts":[{"text":"q"}]},{"role":"model","parts":[{"text":"a"}]}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonEqual(t, convertMessages(tt.msgs), tt.want)
		})
	}
}

func TestToolSchema(t *testing.T) {
	in := `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"default": {"type": "string", "default": "x", "examples": ["a"]},
			"type": {"type": "string", "enum": ["a", "b"], "const": "a"},
			"list": {"type": "array", "items": {"type": "object", "properties": {"n": {"type": "integer", "exclusiveMinimum": 0}}, "unevaluatedProperties": false}},
			"either": {"anyOf": [{"type": "string", "deprecated": true}, {"type": "null"}], "oneOf": []},
			"ref": {"$ref": "#/$defs/Thing"}
		},
		"required": ["type"],
		"$defs": {"Thing": {"type": "object", "properties": {"x": {"type": "boolean", "readOnly": true}}}}
	}`
	want := `{
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"default": {"type": "string"},
			"type": {"type": "string", "enum": ["a", "b"]},
			"list": {"type": "array", "items": {"type": "object", "properties": {"n": {"type": "integer"}}}},
			"either": {"anyOf": [{"type": "string"}, {"type": "null"}]},
			"ref": {"$ref": "#/$defs/Thing"}
		},
		"required": ["type"],
		"$defs": {"Thing": {"type": "object", "properties": {"x": {"type": "boolean"}}}}
	}`
	got, err := toolSchema(json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, json.RawMessage(got), want)

	for _, empty := range []string{``, `null`, `{"type":"object"}`, `{"type":"object","properties":{}}`} {
		got, err := toolSchema(json.RawMessage(empty))
		if err != nil || got != nil {
			t.Errorf("toolSchema(%q) = %s, %v; want nil, nil", empty, got, err)
		}
	}
	for _, bad := range []string{`[1]`, `"x"`, `{`} {
		if _, err := toolSchema(json.RawMessage(bad)); err == nil {
			t.Errorf("toolSchema(%q): want error", bad)
		}
	}
}

func TestBuildRequest(t *testing.T) {
	p := newTestProvider(t, "http://127.0.0.1:1", map[string]string{"thinking_level": "high", "thinking_budget": "0"})
	p.maxTokens = 1000
	req := llm.Request{
		System:    "be nice",
		Messages:  []llm.Message{llm.UserText("hi")},
		MaxTokens: 50,
		Tools: []llm.ToolSpec{
			{Name: "read_file", Description: "Read a file.", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
			{Name: "noargs", Description: "No arguments.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)},
		},
	}
	body, err := p.buildRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, body, `{
		"systemInstruction": {"parts": [{"text": "be nice"}]},
		"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
		"tools": [{"functionDeclarations": [
			{"name": "read_file", "description": "Read a file.", "parametersJsonSchema": {"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}},
			{"name": "noargs", "description": "No arguments."}]}],
		"generationConfig": {"maxOutputTokens": 50, "thinkingConfig": {"includeThoughts": true, "thinkingLevel": "high", "thinkingBudget": 0}}
	}`)

	// No system prompt, no tools, adapter max tokens.
	body, err = p.buildRequest(llm.Request{Messages: []llm.Message{llm.UserText("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if body.SystemInstruction != nil || body.Tools != nil || body.GenerationConfig.MaxOutputTokens != 1000 {
		t.Errorf("unexpected request %+v", body)
	}

	// Thought summaries off and nothing else set: no generationConfig at all.
	p2 := newTestProvider(t, "http://127.0.0.1:1", map[string]string{"include_thoughts": "false"})
	body, err = p2.buildRequest(llm.Request{Messages: []llm.Message{llm.UserText("hi")}})
	if err != nil || body.GenerationConfig != nil {
		t.Errorf("want no generationConfig, got %+v, %v", body.GenerationConfig, err)
	}

	if _, err := p.buildRequest(llm.Request{}); !errors.Is(err, errNoMessages) {
		t.Errorf("empty request: got %v", err)
	}
	if _, err := p.buildRequest(llm.Request{Messages: []llm.Message{llm.UserText("")}}); !errors.Is(err, errNoMessages) {
		t.Errorf("only empty text: got %v", err)
	}
	_, err = p.buildRequest(llm.Request{Messages: []llm.Message{llm.UserText("hi")},
		Tools: []llm.ToolSpec{{Name: "bad", Parameters: json.RawMessage(`[`)}}})
	if err == nil || !strings.Contains(err.Error(), "tool bad") {
		t.Errorf("bad schema: got %v", err)
	}
}

func TestNew(t *testing.T) {
	cases := []struct {
		name    string
		cfg     llm.ProviderConfig
		wantErr string
	}{
		{"defaults", llm.ProviderConfig{Name: "g", APIKey: "k"}, ""},
		{"no key at default base", llm.ProviderConfig{Name: "g"}, "no API key"},
		{"no key with a proxy is fine", llm.ProviderConfig{Name: "g", BaseURL: "http://127.0.0.1:9/v1beta"}, ""},
		{"bad base", llm.ProviderConfig{Name: "g", APIKey: "k", BaseURL: "ftp://x"}, "invalid base URL"},
		{"base with query", llm.ProviderConfig{Name: "g", APIKey: "secret-key", BaseURL: "https://x/v1?key=secret-key"}, "?key=[REDACTED]"},
		{"bad budget", llm.ProviderConfig{Name: "g", APIKey: "k", Extra: map[string]string{"thinking_budget": "lots"}}, "thinking_budget"},
		{"bad include", llm.ProviderConfig{Name: "g", APIKey: "k", Extra: map[string]string{"include_thoughts": "maybe"}}, "include_thoughts"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := New(c.cfg)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("got %v, want error containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Name() != "g" || p.Type() != "gemini" || p.Model() != DefaultModel {
				t.Errorf("got %s %s %s", p.Name(), p.Type(), p.Model())
			}
			if _, ok := p.(llm.ModelLister); !ok {
				t.Error("not a ModelLister")
			}
		})
	}
}

func TestModelPath(t *testing.T) {
	for in, want := range map[string]string{
		"gemini-pro-latest":       "gemini-pro-latest",
		"models/gemini-2.5-flash": "gemini-2.5-flash",
		" gemini-3.5-flash ":      "gemini-3.5-flash",
	} {
		if got, err := modelPath(in); err != nil || got != want {
			t.Errorf("modelPath(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "a/b", "../x", "x?key=1", "x:streamGenerateContent", "x y", "-x"} {
		if _, err := modelPath(bad); err == nil {
			t.Errorf("modelPath(%q): want error", bad)
		}
	}
}

func TestSafeID(t *testing.T) {
	for in, want := range map[string]string{
		"call_123":              "call_123",
		"toolu_01Ab-x":          "toolu_01Ab-x",
		"a.b/c":                 "a_b_c",
		strings.Repeat("x", 70): strings.Repeat("x", 64),
	} {
		if got := safeID(in); got != want {
			t.Errorf("safeID(%q) = %q, want %q", in, got, want)
		}
	}
}
