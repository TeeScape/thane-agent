package anthropic

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// normJSON re-encodes JSON so two documents compare equal regardless of key
// order and spacing.
func normJSON(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("invalid JSON %q: %v", s, err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func user(blocks ...llm.Block) llm.Message { return llm.Message{Role: llm.RoleUser, Blocks: blocks} }
func asst(blocks ...llm.Block) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Blocks: blocks}
}
func text(s string) llm.Block { return llm.Block{Type: llm.BlockText, Text: s} }
func call(id, name, input string) llm.Block {
	return llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(input)}
}
func result(id, out string, isErr bool) llm.Block {
	return llm.Block{Type: llm.BlockToolResult, ToolCallID: id, ToolOutput: out, IsError: isErr}
}
func thinking(s string, meta map[string]string) llm.Block {
	return llm.Block{Type: llm.BlockThinking, Text: s, Meta: meta}
}

func TestConvertMessages(t *testing.T) {
	foreignID := "functions.read_file:0" // e.g. from an OpenAI-compatible server
	hashed := sanitizeID(foreignID)

	tests := []struct {
		name     string
		in       []llm.Message
		want     string
		thinking int
	}{
		{
			name: "plain text",
			in:   []llm.Message{llm.UserText("hi")},
			want: `[{"role":"user","content":[{"type":"text","text":"hi"}]}]`,
		},
		{
			name: "empty and whitespace text dropped, empty message dropped, neighbours merged",
			in: []llm.Message{
				llm.UserText("one"),
				asst(text(""), text("  \n")),
				user(text("two"), text("")),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}]`,
		},
		{
			name: "anthropic thinking kept (even with empty text), foreign thinking dropped",
			in: []llm.Message{
				llm.UserText("q"),
				asst(
					thinking("", map[string]string{metaSignature: "sig1"}),
					thinking("gemini thoughts", map[string]string{"gemini.thought_signature": "g"}),
					thinking("openai reasoning", nil),
					text("a"),
				),
				llm.UserText("q2"),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"q"}]},
				{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"sig1"},{"type":"text","text":"a"}]},
				{"role":"user","content":[{"type":"text","text":"q2"}]}]`,
			thinking: 1,
		},
		{
			name: "redacted thinking",
			in: []llm.Message{
				llm.UserText("q"),
				asst(thinking("", map[string]string{metaRedacted: "ENC"}), text("a")),
				llm.UserText("q2"),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"q"}]},
				{"role":"assistant","content":[{"type":"redacted_thinking","data":"ENC"},{"type":"text","text":"a"}]},
				{"role":"user","content":[{"type":"text","text":"q2"}]}]`,
			thinking: 1,
		},
		{
			name: "foreign tool ids sanitised consistently, valid ids unchanged",
			in: []llm.Message{
				llm.UserText("go"),
				asst(call(foreignID, "read_file", `{"path":"a"}`), call("call_2", "list_dir", `{}`)),
				user(result(foreignID, "content", false), result("call_2", "a\nb", false)),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"go"}]},
				{"role":"assistant","content":[
					{"type":"tool_use","id":"` + hashed + `","name":"read_file","input":{"path":"a"}},
					{"type":"tool_use","id":"call_2","name":"list_dir","input":{}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"` + hashed + `","content":"content"},
					{"type":"tool_result","tool_use_id":"call_2","content":"a\nb"}]}]`,
		},
		{
			name: "consecutive user messages merged with tool results first",
			in: []llm.Message{
				llm.UserText("go"),
				asst(call("c1", "bash", `{"command":"ls"}`)),
				user(text("note before"), result("c1", "ok", false)),
				llm.UserText("and then"),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"go"}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"bash","input":{"command":"ls"}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"c1","content":"ok"},
					{"type":"text","text":"note before"},
					{"type":"text","text":"and then"}]}]`,
		},
		{
			name: "invalid and empty tool input become {}; empty output omitted; is_error kept",
			in: []llm.Message{
				llm.UserText("go"),
				asst(call("c1", "bash", `{"command":`), call("c2", "bash", ``), call("c3", "bash", `["x"]`)),
				user(result("c1", "", true), result("c2", " \n", false), result("c3", "x", true)),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"go"}]},
				{"role":"assistant","content":[
					{"type":"tool_use","id":"c1","name":"bash","input":{}},
					{"type":"tool_use","id":"c2","name":"bash","input":{}},
					{"type":"tool_use","id":"c3","name":"bash","input":{}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"c1","is_error":true},
					{"type":"tool_result","tool_use_id":"c2"},
					{"type":"tool_result","tool_use_id":"c3","content":"x","is_error":true}]}]`,
		},
		{
			name: "blocks in the wrong role and unknown roles dropped",
			in: []llm.Message{
				user(text("q"), call("c1", "bash", `{}`), thinking("t", map[string]string{metaSignature: "s"})),
				asst(result("c9", "x", false), text("a")),
				{Role: "system", Blocks: []llm.Block{text("ignored")}},
				llm.UserText("q2"),
			},
			want: `[{"role":"user","content":[{"type":"text","text":"q"}]},
				{"role":"assistant","content":[{"type":"text","text":"a"}]},
				{"role":"user","content":[{"type":"text","text":"q2"}]}]`,
		},
		{
			name: "history starting with the assistant gets a user placeholder",
			in:   []llm.Message{asst(text("summary")), llm.UserText("continue")},
			want: `[{"role":"user","content":[{"type":"text","text":"` + placeholderFirstUser + `"}]},
				{"role":"assistant","content":[{"type":"text","text":"summary"}]},
				{"role":"user","content":[{"type":"text","text":"continue"}]}]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, n := convertMessages(tc.in, nil)
			if g, w := mustJSON(t, got), normJSON(t, tc.want); normJSON(t, g) != w {
				t.Errorf("messages\n got: %s\nwant: %s", g, w)
			}
			if n != tc.thinking {
				t.Errorf("thinking count = %d, want %d", n, tc.thinking)
			}
		})
	}
}

func TestConvertSkipsRejectedThinking(t *testing.T) {
	keep := thinking("keep", map[string]string{metaSignature: "good"})
	drop := thinking("drop", map[string]string{metaSignature: "bad"})
	in := []llm.Message{llm.UserText("q"), asst(drop, keep, text("a")), llm.UserText("q2")}
	bad := thinkingKey(drop)
	got, n := convertMessages(in, func(b llm.Block) bool { return thinkingKey(b) == bad })
	s := mustJSON(t, got)
	if strings.Contains(s, `"bad"`) || !strings.Contains(s, `"good"`) || n != 1 {
		t.Errorf("got %s (thinking=%d)", s, n)
	}
}

func TestSanitizeID(t *testing.T) {
	for _, id := range []string{"toolu_01AbC", "call_1", "a-b_c", strings.Repeat("x", 64)} {
		if got := sanitizeID(id); got != id {
			t.Errorf("sanitizeID(%q) = %q, want unchanged", id, got)
		}
	}
	seen := map[string]string{}
	for _, id := range []string{"", "a.b", "a:b", "a b", "ไทย", strings.Repeat("x", 65), "call/1"} {
		got := sanitizeID(id)
		if !validID(got) {
			t.Errorf("sanitizeID(%q) = %q is not a valid id", id, got)
		}
		if again := sanitizeID(id); again != got {
			t.Errorf("sanitizeID(%q) not deterministic: %q vs %q", id, got, again)
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("sanitizeID collision: %q and %q -> %q", prev, id, got)
		}
		seen[got] = id
	}
}

func TestObjectJSON(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{``, `{}`, true},
		{`  `, `{}`, true},
		{`{"a":1}`, `{"a":1}`, true},
		{` {"a": [1, 2]} `, `{"a": [1, 2]}`, true},
		{`{"a":`, `{}`, false},
		{`[1]`, `{}`, false},
		{`"s"`, `{}`, false},
		{`null`, `{}`, false},
	}
	for _, tc := range tests {
		got, ok := objectJSON([]byte(tc.in))
		if string(got) != tc.want || ok != tc.ok {
			t.Errorf("objectJSON(%q) = %s, %v; want %s, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// history3 has three user turns with tool use in between.
func history3() []llm.Message {
	return []llm.Message{
		llm.UserText("first"),
		asst(text("ok"), call("c1", "read_file", `{"path":"a"}`)),
		user(result("c1", "data", false)),
		asst(text("done")),
		llm.UserText("third"),
	}
}

func tools3() []llm.ToolSpec {
	schema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
	return []llm.ToolSpec{
		{Name: "read_file", Description: "Read", Parameters: schema},
		{Name: "list_dir", Description: "List", Parameters: schema},
		{Name: "bash", Description: "Run", Parameters: nil},
	}
}

// decoded is the subset of a request body the tests inspect.
type decoded struct {
	Model        string          `json:"model"`
	MaxTokens    int             `json:"max_tokens"`
	Stream       bool            `json:"stream"`
	System       []apiBlock      `json:"system"`
	Tools        []apiTool       `json:"tools"`
	Messages     []apiMessage    `json:"messages"`
	Thinking     json.RawMessage `json:"thinking"`
	OutputConfig json.RawMessage `json:"output_config"`
}

func decodeBody(t *testing.T, body []byte) decoded {
	t.Helper()
	var d decoded
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, body)
	}
	return d
}

func TestBuildRequestBasics(t *testing.T) {
	req := llm.Request{System: "You are <thane> & friends", Messages: history3(), Tools: tools3()}
	b, err := buildRequest("claude-opus-5-5", 64000, options{}, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b.body), "<thane> & friends") {
		t.Errorf("HTML characters were escaped: %s", b.body)
	}
	d := decodeBody(t, b.body)
	if d.Model != "claude-opus-5-5" || d.MaxTokens != 64000 || !d.Stream {
		t.Errorf("model/max_tokens/stream = %q/%d/%v", d.Model, d.MaxTokens, d.Stream)
	}
	if len(d.System) != 1 || d.System[0].Text != req.System || d.System[0].Type != "text" {
		t.Errorf("system = %+v", d.System)
	}
	if len(d.Tools) != 3 || normJSON(t, string(d.Tools[2].InputSchema)) != `{"properties":{},"type":"object"}` {
		t.Errorf("tools = %+v", d.Tools)
	}
	if len(b.betas) != 0 {
		t.Errorf("unexpected betas %v", b.betas)
	}
}

func TestBuildRequestCacheBreakpoints(t *testing.T) {
	count := func(body []byte) int { return strings.Count(string(body), `"cache_control"`) }

	b, err := buildRequest("claude-opus-5-5", 1000, options{}, llm.Request{System: "sys", Messages: history3(), Tools: tools3()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(b.body); n != 4 {
		t.Fatalf("%d breakpoints, want 4 (the API maximum)", n)
	}
	d := decodeBody(t, b.body)
	if d.System[0].CacheControl == nil {
		t.Error("no breakpoint on the system block")
	}
	if d.Tools[2].CacheControl == nil || d.Tools[0].CacheControl != nil || d.Tools[1].CacheControl != nil {
		t.Error("breakpoint must be on the last tool only")
	}
	// messages: user, assistant, user(tool_result), assistant, user
	last := d.Messages[4].Content
	prev := d.Messages[2].Content
	if last[len(last)-1].CacheControl == nil || prev[len(prev)-1].CacheControl == nil {
		t.Errorf("breakpoints missing on the last two user messages: %s", b.body)
	}
	if d.Messages[0].Content[0].CacheControl != nil {
		t.Error("the first user message must not be marked (only the last two)")
	}

	// Without system or tools, and with a single user message.
	b, err = buildRequest("claude-opus-5-5", 1000, options{}, llm.Request{Messages: []llm.Message{llm.UserText("x")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(b.body); n != 1 {
		t.Errorf("%d breakpoints, want 1", n)
	}
}

func TestBuildRequestNeverSendsEmptyText(t *testing.T) {
	req := llm.Request{
		System: "   ",
		Messages: []llm.Message{
			user(text(""), text("q")),
			asst(text(""), thinking("", nil), call("c1", "bash", `{}`), text(" ")),
			user(result("c1", "", false), text("\n")),
		},
	}
	b, err := buildRequest("claude-opus-5-5", 1000, options{}, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := decodeBody(t, b.body)
	if len(d.System) != 0 {
		t.Errorf("blank system prompt was sent: %+v", d.System)
	}
	for _, m := range d.Messages {
		for _, c := range m.Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) == "" {
				t.Errorf("empty text block sent: %s", b.body)
			}
		}
	}
}

func TestBuildRequestErrors(t *testing.T) {
	if _, err := buildRequest("m", 1000, options{}, llm.Request{}, nil); err == nil {
		t.Error("no error for a request without messages")
	}
	bad := llm.Request{Messages: []llm.Message{llm.UserText("x")},
		Tools: []llm.ToolSpec{{Name: "t", Parameters: json.RawMessage(`{"type":`)}}}
	if _, err := buildRequest("m", 1000, options{}, bad, nil); err == nil {
		t.Error("no error for an invalid tool schema")
	}
	big := llm.Request{Messages: []llm.Message{llm.UserText("x")}}
	if _, err := buildRequest("claude-haiku-4-5", 2000, options{budget: 4096}, big, nil); err == nil {
		t.Error("no error for thinking_budget >= max_tokens")
	}
}

func TestThinkingOptions(t *testing.T) {
	tests := []struct {
		model    string
		extra    map[string]string
		thinking string // "" = field absent
		output   string
		betas    string
	}{
		{"claude-opus-5-5", nil, `{"type":"adaptive","display":"summarized"}`, "", ""},
		{"us.anthropic.claude-opus-5-5", nil, `{"type":"adaptive","display":"summarized"}`, "", ""},
		{"claude-sonnet-5-5", nil, `{"type":"adaptive","display":"summarized"}`, "", ""},
		{"claude-fable-5-2", nil, `{"type":"adaptive","display":"summarized"}`, "", ""},
		{"claude-opus-4-8", nil, "", "", ""},
		{"claude-haiku-4-5", nil, "", "", ""},
		{"claude-opus-4-8", map[string]string{"thinking": "adaptive"}, `{"type":"adaptive","display":"summarized"}`, "", ""},
		{"claude-sonnet-4-6", map[string]string{"thinking": "adaptive"}, `{"type":"adaptive"}`, "", ""},
		{"claude-opus-5-5", map[string]string{"thinking": "omit"}, "", "", ""},
		{"claude-opus-5", map[string]string{"thinking": "disabled"}, `{"type":"disabled"}`, "", ""},
		{"claude-sonnet-5-5", map[string]string{"thinking": "between_tools"}, `{"type":"between_tools"}`, "", ""},
		{"claude-haiku-4-5", map[string]string{"thinking_budget": "2048"}, `{"type":"enabled","budget_tokens":2048}`, "", ""},
		{"claude-opus-5-5", map[string]string{"thinking_display": "omitted"}, `{"type":"adaptive","display":"omitted"}`, "", ""},
		{"claude-opus-5-5", map[string]string{"thinking_display": "updates"}, `{"type":"adaptive","display":"updates"}`, "", betaDisplayUpdates},
		{"claude-opus-5-5", map[string]string{"effort": "high"}, `{"type":"adaptive","display":"summarized"}`, `{"effort":"high"}`, ""},
	}
	for _, tc := range tests {
		o, err := parseExtra(tc.extra)
		if err != nil {
			t.Fatalf("%s %v: %v", tc.model, tc.extra, err)
		}
		b, err := buildRequest(tc.model, 64000, o, llm.Request{Messages: []llm.Message{llm.UserText("x")}}, nil)
		if err != nil {
			t.Fatalf("%s %v: %v", tc.model, tc.extra, err)
		}
		d := decodeBody(t, b.body)
		check := func(what, got, want string) {
			if want == "" {
				if got != "" {
					t.Errorf("%s %v: %s = %s, want absent", tc.model, tc.extra, what, got)
				}
				return
			}
			if got == "" || normJSON(t, got) != normJSON(t, want) {
				t.Errorf("%s %v: %s = %s, want %s", tc.model, tc.extra, what, got, want)
			}
		}
		check("thinking", string(d.Thinking), tc.thinking)
		check("output_config", string(d.OutputConfig), tc.output)
		if got := strings.Join(b.betas, ","); got != tc.betas {
			t.Errorf("%s %v: betas = %q, want %q", tc.model, tc.extra, got, tc.betas)
		}
	}
}

func TestParseExtraErrors(t *testing.T) {
	for _, extra := range []map[string]string{
		{"effort": "extreme"},
		{"thinking": "enabled"},
		{"thinking_display": "full"},
		{"thinking_budget": "abc"},
		{"thinking_budget": "100"},
	} {
		if _, err := parseExtra(extra); err == nil {
			t.Errorf("parseExtra(%v): no error", extra)
		}
	}
	if _, err := parseExtra(map[string]string{"reasoning_effort": "high"}); err != nil {
		t.Errorf("unknown keys must be ignored: %v", err)
	}
}

func TestDefaultMaxTokens(t *testing.T) {
	tests := map[string]int{
		"claude-opus-5-5":                   64000,
		"claude-sonnet-4-6":                 64000,
		"claude-haiku-4-5-20251001":         64000,
		"anthropic.claude-opus-5-5":         64000,
		"claude-opus-4-1-20250805":          32000,
		"claude-opus-4-20250514":            32000,
		"claude-opus-4-5":                   64000,
		"claude-3-7-sonnet-20250219":        64000,
		"claude-3-5-haiku-20241022":         8192,
		"claude-3-opus-20240229":            4096,
		"some-other-anthropic-compat-model": 16000,
	}
	for model, want := range tests {
		if got := defaultMaxTokens(model); got != want {
			t.Errorf("defaultMaxTokens(%q) = %d, want %d", model, got, want)
		}
	}
}

// toolIDsOf returns the tool_use ids of each assistant message and the
// tool_result ids of each user message, in order.
func toolIDsOf(msgs []apiMessage) (uses [][]string, results [][]string) {
	for _, m := range msgs {
		var ids []string
		for _, b := range m.Content {
			switch {
			case m.Role == "assistant" && b.Type == "tool_use":
				ids = append(ids, b.ID)
			case m.Role == "user" && b.Type == "tool_result":
				ids = append(ids, b.ToolUseID)
			}
		}
		if m.Role == "assistant" {
			uses = append(uses, ids)
		} else {
			results = append(results, ids)
		}
	}
	return uses, results
}

// Histories from producers that restart their numbering (ollama text calls,
// a resumed Gemini session, an id-less compatible server) repeat tool ids
// across turns; the API rejects repeated tool_use ids, so they are remapped
// deterministically, each result keeping its own call (finding E2).
func TestConvertDedupsToolIDs(t *testing.T) {
	in := []llm.Message{
		llm.UserText("go"),
		asst(call("call_1", "read_file", `{"path":"a"}`)),
		user(result("call_1", "A", false)),
		asst(call("call_1", "read_file", `{"path":"b"}`), call("call_2", "glob", `{}`)),
		user(result("call_2", "G", false), result("call_1", "B", false)),
		// Two calls with the same id in one message (a foreign history),
		// answered in order; the turn spans two merged assistant messages
		// and its results two merged user messages.
		asst(call("call_1", "bash", `{"command":"x"}`), call("call_1", "bash", `{"command":"y"}`)),
		asst(call("bad id!", "bash", `{"command":"z"}`)),
		llm.UserText("(interrupted)"),
		user(result("call_1", "X", false), result("call_1", "Y", false), result("bad id!", "Z", false)),
		asst(text("done")),
		llm.UserText("again"),
		asst(call("call_1", "list_dir", `{}`)),
		user(result("call_1", "L", false)),
	}
	got, _ := convertMessages(in, nil)
	uses, results := toolIDsOf(got)

	seen := map[string]bool{}
	for _, turn := range uses {
		for _, id := range turn {
			if !validID(id) || seen[id] {
				t.Errorf("tool_use id %q invalid or repeated (all: %v)", id, uses)
			}
			seen[id] = true
		}
	}
	// The first use of an id is sent unchanged.
	if uses[0][0] != "call_1" || uses[1][1] != "call_2" {
		t.Errorf("first uses changed: %v", uses)
	}
	// Pairing: results[i] answers uses[i] (results[0] is the "go" text).
	want := [][]string{
		{uses[0][0]},
		{uses[1][1], uses[1][0]},
		{uses[2][0], uses[2][1], uses[2][2]},
		nil, // "again"
		{uses[4][0]},
	}
	if !reflect.DeepEqual(results[1:], want) {
		t.Errorf("results %v, want %v (uses %v)", results[1:], want, uses)
	}
	// The results carry their own outputs: X goes with command x, Y with y.
	var outputs []string
	for _, b := range got[6].Content {
		if b.Type == "tool_result" {
			outputs = append(outputs, b.Content)
		}
	}
	if strings.Join(outputs, "") != "XYZ" {
		t.Errorf("outputs = %v", outputs)
	}

	// Deterministic and prefix-stable: the same history gives the same
	// bytes, and a shorter history the same ids for what it shares, so the
	// prompt cache keeps working.
	again, _ := convertMessages(in, nil)
	if mustJSON(t, again) != mustJSON(t, got) {
		t.Error("conversion is not deterministic")
	}
	prefix, _ := convertMessages(in[:9], nil)
	pu, _ := toolIDsOf(prefix)
	if !reflect.DeepEqual(pu, uses[:3]) {
		t.Errorf("prefix ids %v differ from %v", pu, uses[:3])
	}
}
