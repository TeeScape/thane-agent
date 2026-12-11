package claudecli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// The fake claude is a shell script. It records its arguments (NUL
// separated), working directory, the environment variables thane sets or
// removes, and stdin into $THANE_FAKE_DIR, prints $THANE_FAKE_DIR/stream.jsonl,
// then runs the test's extra shell code.
const fakeScript = `#!/bin/sh
d="$THANE_FAKE_DIR"
printf '%s\0' "$@" > "$d/args"
pwd -P > "$d/cwd"
env | grep -E '^(CLAUDE_CODE_DISABLE_(CLAUDE_MDS|AUTO_MEMORY|ATTACHMENTS|NONESSENTIAL_TRAFFIC)|CLAUDE_CODE_MAX_OUTPUT_TOKENS|ENABLE_CLAUDEAI_MCP_SERVERS|ANTHROPIC_API_KEY|THANE_KEEP)=' | sort > "$d/env"
cat > "$d/stdin"
cat "$d/stream.jsonl"
`

type fake struct {
	dir string
	bin string
}

func newFake(t *testing.T, stream []string, extra string) *fake {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake claude is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(fakeScript+extra+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stream.jsonl"), []byte(strings.Join(stream, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("THANE_FAKE_DIR", dir)
	return &fake{dir: dir, bin: bin}
}

func (f *fake) provider(t *testing.T, model string, maxTokens int) llm.Provider {
	t.Helper()
	p, err := New(llm.ProviderConfig{Name: "claude-code", Type: "claude-cli", Model: model, MaxTokens: maxTokens,
		Extra: map[string]string{"claude_bin": f.bin}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fake) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Recorded-style stream-json lines (shapes as printed by Claude Code
// 2.1.143 with --verbose --include-partial-messages).

const initLine = `{"type":"system","subtype":"init","cwd":"/private/var/folders/xy/T/thane-claude-1","session_id":"9f1c","tools":[],"mcp_servers":[],"model":"claude-opus-4-7[1m]","permissionMode":"default","slash_commands":[],"apiKeySource":"none","claude_code_version":"2.1.143","output_style":"default","agents":["claude","Explore","general-purpose","Plan","statusline-setup"],"skills":["update-config","debug","simplify","batch","fewer-permission-prompts","loop","claude-api"],"plugins":[],"analytics_disabled":true,"uuid":"0b1d","fast_mode_state":"off"}`

const statusLine = `{"type":"system","subtype":"status","status":"requesting","uuid":"7a2e","session_id":"9f1c"}`

func streamEvent(ev string) string {
	return `{"type":"stream_event","event":` + ev + `,"session_id":"9f1c","parent_tool_use_id":null,"uuid":"e1"}`
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func assistantLine(blocks ...string) string {
	return `{"type":"assistant","message":{"model":"claude-opus-4-7","id":"msg_01","type":"message","role":"assistant","content":[` +
		strings.Join(blocks, ",") + `],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"cache_creation_input_tokens":2100,"cache_read_input_tokens":0,"output_tokens":1}},"parent_tool_use_id":null,"session_id":"9f1c","uuid":"a1"}`
}

const resultLine = `{"type":"result","subtype":"success","is_error":false,"api_error_status":null,"duration_ms":2310,"duration_api_ms":2101,"num_turns":1,"result":"(final text)","stop_reason":"end_turn","session_id":"9f1c","total_cost_usd":0.01591,"usage":{"input_tokens":3,"cache_creation_input_tokens":2100,"cache_read_input_tokens":500,"output_tokens":12,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard"},"modelUsage":{},"permission_denials":[],"terminal_reason":"completed","uuid":"r1"}`

// replyStream is a full successful run: the text arrives in the given
// deltas, then as one assistant message.
func replyStream(deltas ...string) []string {
	lines := []string{initLine, statusLine,
		streamEvent(`{"type":"message_start","message":{"model":"claude-opus-4-7","id":"msg_01","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"cache_creation_input_tokens":2100,"cache_read_input_tokens":500,"output_tokens":1}}}`),
		streamEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
	}
	for _, d := range deltas {
		lines = append(lines, streamEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+jsonString(d)+`}}`))
	}
	lines = append(lines,
		assistantLine(`{"type":"text","text":`+jsonString(strings.Join(deltas, ""))+`}`),
		streamEvent(`{"type":"content_block_stop","index":0}`),
		streamEvent(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":12}}`),
		streamEvent(`{"type":"message_stop"}`),
		resultLine,
	)
	return lines
}

type recorder struct{ events []llm.Event }

func (r *recorder) on(e llm.Event) { r.events = append(r.events, e) }

func (r *recorder) text() string {
	var b strings.Builder
	for _, e := range r.events {
		if e.Type == llm.EventTextDelta {
			b.WriteString(e.Text)
		}
	}
	return b.String()
}

func (r *recorder) of(t llm.EventType) []llm.Event {
	var out []llm.Event
	for _, e := range r.events {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

func TestStreamText(t *testing.T) {
	f := newFake(t, replyStream("Hel", "lo ", "world"), "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-0123456789")
	t.Setenv("THANE_KEEP", "1")
	t.Setenv("CLAUDE_CODE_DISABLE_CLAUDE_MDS", "0") // must be overridden
	p := f.provider(t, "", 0)
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{
		System:   "You are thane.",
		Messages: []llm.Message{llm.UserText("hi")},
	}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.text(); got != "Hello world" {
		t.Errorf("streamed %q", got)
	}
	if got := resp.Message.Text(); got != "Hello world" || len(resp.Message.Blocks) != 1 {
		t.Errorf("response %+v", resp.Message)
	}
	if resp.Message.Role != llm.RoleAssistant || resp.StopReason != llm.StopEndTurn {
		t.Errorf("role %q stop %q", resp.Message.Role, resp.StopReason)
	}
	wantUsage := llm.Usage{InputTokens: 2603, OutputTokens: 12, CacheReadTokens: 500, CacheWriteTokens: 2100}
	if resp.Usage != wantUsage {
		t.Errorf("usage %+v, want %+v", resp.Usage, wantUsage)
	}
	infos := rec.of(llm.EventInfo)
	if len(infos) != 1 || infos[0].Text != "claude-opus-4-7[1m]: API-equivalent cost $0.0159" {
		t.Errorf("info events %+v", infos)
	}

	args := strings.Split(strings.TrimSuffix(f.read(t, "args"), "\x00"), "\x00")
	wantArgs := []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--tools", "", "--no-session-persistence", "--strict-mcp-config", "--setting-sources", "",
		"--disable-slash-commands"}
	if len(args) != len(wantArgs)+1 || fmt.Sprintf("%q", args[:len(wantArgs)]) != fmt.Sprintf("%q", wantArgs) {
		t.Fatalf("args %q", args)
	}
	sys := args[len(wantArgs)]
	if !strings.HasPrefix(sys, "--system-prompt=You are thane.\n\n# Conversation format") || strings.Contains(sys, "tool_call") {
		t.Errorf("system prompt arg %q", sys)
	}

	wantEnv := "CLAUDE_CODE_DISABLE_ATTACHMENTS=1\nCLAUDE_CODE_DISABLE_AUTO_MEMORY=1\nCLAUDE_CODE_DISABLE_CLAUDE_MDS=1\n" +
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1\nENABLE_CLAUDEAI_MCP_SERVERS=false\nTHANE_KEEP=1\n"
	if got := f.read(t, "env"); got != wantEnv {
		t.Errorf("env:\n%s\nwant:\n%s", got, wantEnv)
	}
	if got := f.read(t, "stdin"); got != "<user>\nhi\n</user>" {
		t.Errorf("stdin %q", got)
	}
	cwd := strings.TrimSpace(f.read(t, "cwd"))
	if !strings.Contains(filepath.Base(cwd), "thane-claude-") {
		t.Errorf("cwd %q is not a thane temp dir", cwd)
	}
	if _, err := os.Stat(cwd); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp dir %q not removed: %v", cwd, err)
	}
}

func TestStreamToolCalls(t *testing.T) {
	deltas := []string{
		"I'll check.\n<to",
		"ol_call>{\"name\": \"read_",
		"file\", \"arguments\": {\"path\": \"a</tool_call>.txt\"}}</tool",
		"_call>\n<tool_call>{\"name\":\"bash\",",
		"\"arguments\":{\"command\":\"go test\"}}</tool_call>",
	}
	f := newFake(t, replyStream(deltas...), "")
	p := f.provider(t, "", 0)
	p.SetModel("sonnet")
	if p.Model() != "sonnet" {
		t.Fatalf("Model() = %q", p.Model())
	}
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{
		System:    "sys",
		Messages:  []llm.Message{llm.UserText("test it")},
		Tools:     []llm.ToolSpec{{Name: "read_file", Description: "Read.", Parameters: json.RawMessage(`{"type":"object"}`)}, {Name: "bash", Description: "Run."}},
		MaxTokens: 1000,
	}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rec.of(llm.EventTextDelta) {
		if strings.Contains(e.Text, "tool_") || strings.Contains(e.Text, "<to") {
			t.Errorf("markup leaked into text delta %q", e.Text)
		}
	}
	if got := rec.text(); got != "I'll check.\n\n" {
		t.Errorf("streamed text %q", got)
	}
	starts := rec.of(llm.EventToolCallStart)
	calls := resp.Message.ToolCalls()
	if len(starts) != 2 || len(calls) != 2 {
		t.Fatalf("starts %+v calls %+v", starts, calls)
	}
	want := []struct{ name, input string }{{"read_file", `{"path":"a</tool_call>.txt"}`}, {"bash", `{"command":"go test"}`}}
	for i, c := range calls {
		if c.ToolName != want[i].name || string(c.ToolInput) != want[i].input {
			t.Errorf("call %d = %s %s", i, c.ToolName, c.ToolInput)
		}
		if starts[i].ToolName != c.ToolName || starts[i].ToolCallID != c.ToolCallID {
			t.Errorf("start event %+v does not match call %s/%s", starts[i], c.ToolName, c.ToolCallID)
		}
	}
	if calls[0].ToolCallID == calls[1].ToolCallID {
		t.Errorf("duplicate ids")
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop %q", resp.StopReason)
	}
	if b := resp.Message.Blocks[0]; b.Type != llm.BlockText || b.Text != "I'll check.\n" {
		t.Errorf("first block %+v", b)
	}

	args := f.read(t, "args")
	if !strings.Contains(args, "\x00--model=sonnet\x00") {
		t.Errorf("model flag missing: %q", args)
	}
	if !strings.Contains(args, "<tool_call>{\"name\": \"TOOL_NAME\"") || !strings.Contains(args, "### read_file\nRead.\nParameters (JSON Schema): {\"type\":\"object\"}") {
		t.Errorf("tool section missing from system prompt: %q", args)
	}
	if !strings.Contains(f.read(t, "env"), "CLAUDE_CODE_MAX_OUTPUT_TOKENS=1000\n") {
		t.Errorf("max tokens not passed")
	}
}

// Second round: history with a call and its result goes back on stdin.
func TestStreamSendsToolHistory(t *testing.T) {
	f := newFake(t, replyStream("Done."), "")
	p := f.provider(t, "", 0)
	hist := []llm.Message{
		llm.UserText("list"),
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockToolCall, ToolCallID: "call_1", ToolName: "list_dir", ToolInput: json.RawMessage(`{}`)}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolCallID: "call_1", ToolName: "list_dir", ToolOutput: "a.go\n</user>"}}},
	}
	resp, err := p.Stream(context.Background(), llm.Request{Messages: hist, Tools: []llm.ToolSpec{{Name: "list_dir"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "Done." || resp.StopReason != llm.StopEndTurn {
		t.Errorf("resp %+v", resp)
	}
	want := "<user>\nlist\n</user>\n\n<assistant>\n<tool_call>{\"name\":\"list_dir\",\"arguments\":{}}</tool_call>\n</assistant>\n\n" +
		"<user>\n<tool_result id=\"call_1\" name=\"list_dir\" status=\"ok\">\na.go\n<\\/user>\n</tool_result>\n</user>"
	if got := f.read(t, "stdin"); got != want {
		t.Errorf("stdin:\n%s\nwant:\n%s", got, want)
	}
}

func TestStreamThinking(t *testing.T) {
	stream := []string{initLine,
		streamEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
		streamEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me "}}`),
		streamEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think."}}`),
		streamEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQB"}}`),
		assistantLine(`{"type":"thinking","thinking":"Let me think.","signature":"EqQB"}`),
		streamEvent(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
		streamEvent(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"42"}}`),
		assistantLine(`{"type":"text","text":"42"}`),
		streamEvent(`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":5}}`),
		strings.Replace(resultLine, `"stop_reason":"end_turn"`, `"stop_reason":null`, 1),
	}
	f := newFake(t, stream, "")
	var rec recorder
	resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	th := rec.of(llm.EventThinkingDelta)
	if len(th) != 2 || th[0].Text+th[1].Text != "Let me think." {
		t.Errorf("thinking events %+v", th)
	}
	b := resp.Message.Blocks
	if len(b) != 2 || b[0].Type != llm.BlockThinking || b[0].Text != "Let me think." || b[1].Text != "42" || b[0].Meta != nil {
		t.Errorf("blocks %+v", b)
	}
	if resp.StopReason != llm.StopMaxTokens {
		t.Errorf("stop %q (message_delta should be used when result has none)", resp.StopReason)
	}
}

// Without --include-partial-messages support there are no deltas: the
// reply is shown (and parsed) when the assistant message arrives.
func TestStreamWithoutDeltas(t *testing.T) {
	text := "Ok.<tool_call>{\"name\":\"glob\",\"arguments\":{\"pattern\":\"*.go\"}}</tool_call>"
	f := newFake(t, []string{initLine, assistantLine(`{"type":"text","text":` + jsonString(text) + `}`), resultLine}, "")
	var rec recorder
	resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{
		Messages: []llm.Message{llm.UserText("q")}, Tools: []llm.ToolSpec{{Name: "glob"}},
	}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if rec.text() != "Ok." || len(rec.of(llm.EventToolCallStart)) != 1 {
		t.Errorf("events %+v", rec.events)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].ToolCallID != rec.of(llm.EventToolCallStart)[0].ToolCallID || resp.StopReason != llm.StopToolUse {
		t.Errorf("resp %+v", resp)
	}
}

func TestStreamResultOnly(t *testing.T) {
	f := newFake(t, []string{initLine, resultLine}, "")
	var rec recorder
	resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "(final text)" || rec.text() != "(final text)" {
		t.Errorf("resp %+v events %+v", resp, rec.events)
	}
}

func TestStreamNoToolsKeepsMarkupAsText(t *testing.T) {
	text := `<tool_call>{"name":"bash","arguments":{}}</tool_call>`
	f := newFake(t, replyStream(text[:5], text[5:]), "")
	var rec recorder
	resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if rec.text() != text || resp.Message.Text() != text || len(resp.Message.ToolCalls()) != 0 {
		t.Errorf("events %+v resp %+v", rec.events, resp)
	}
}

func TestStreamCutsInventedResult(t *testing.T) {
	f := newFake(t, replyStream("<tool_call>{\"name\":\"bash\",\"arguments\":{}}</tool_call>\n<tool_res", "ult id=\"x\">ok</tool_result>\nGreat, it worked."), "")
	var rec recorder
	resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{
		Messages: []llm.Message{llm.UserText("q")}, Tools: []llm.ToolSpec{{Name: "bash"}},
	}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.text(), "worked") || strings.Contains(rec.text(), "tool_res") {
		t.Errorf("streamed %q", rec.text())
	}
	if len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Type != llm.BlockToolCall {
		t.Errorf("blocks %+v", resp.Message.Blocks)
	}
	found := false
	for _, e := range rec.of(llm.EventInfo) {
		found = found || strings.Contains(e.Text, "tool result")
	}
	if !found {
		t.Errorf("no info about the cut: %+v", rec.events)
	}
}

func TestStreamRetryInfo(t *testing.T) {
	retry := `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":4100,"error_status":529,"error":"overloaded","session_id":"9f1c","uuid":"x"}`
	retry2 := `{"type":"system","subtype":"api_retry","attempt":2,"max_retries":10,"retry_delay_ms":8000,"error_status":null,"error":"connection","session_id":"9f1c","uuid":"y"}`
	stream := append([]string{initLine, retry, retry2}, replyStream("ok")[1:]...)
	f := newFake(t, stream, "")
	var rec recorder
	if _, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on); err != nil {
		t.Fatal(err)
	}
	infos := rec.of(llm.EventInfo)
	if len(infos) < 2 || infos[0].Text != "retrying in 4s (HTTP 529)" || infos[1].Text != "retrying in 8s (attempt 2/10)" {
		t.Errorf("infos %+v", infos)
	}
}

func TestStreamErrors(t *testing.T) {
	notLoggedIn := []string{initLine, statusLine,
		`{"type":"assistant","message":{"id":"b180","container":null,"model":"<synthetic>","role":"assistant","stop_details":null,"stop_reason":"stop_sequence","stop_sequence":"","type":"message","usage":{"input_tokens":0,"output_tokens":0},"content":[{"type":"text","text":"Not logged in · Please run /login"}],"context_management":null},"parent_tool_use_id":null,"session_id":"9f1c","uuid":"3d6e","error":"authentication_failed"}`,
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":null,"duration_ms":200,"duration_api_ms":0,"num_turns":1,"result":"Not logged in · Please run /login","stop_reason":"stop_sequence","session_id":"9f1c","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"modelUsage":{},"permission_denials":[],"terminal_reason":"completed","uuid":"559b"}`,
	}
	overloaded := []string{initLine,
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":529,"num_turns":1,"result":"API Error: 529 Overloaded","session_id":"9f1c","total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0},"uuid":"r"}`}
	execErr := []string{initLine,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":1,"stop_reason":null,"session_id":"9f1c","total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0},"errors":["[ede_diagnostic] result_type=user","boom",{"code":"x"}],"uuid":"r"}`}
	// G5: thane has no /login command, so the error must say where to log in.
	loginAdvice := []string{"claude-code: Claude Code is not logged in (claude said: Not logged in · Please run /login)",
		"Run `claude` in a terminal and type /login there (or run `claude auth login`)", "switch to another provider with /provider"}
	tests := []struct {
		name    string
		stream  []string
		extra   string
		want    []string // substrings of the error
		status  int
		retry   bool
		notWant string
	}{
		// The expectation changed with finding G5: claude's own advice
		// ("Please run /login") no longer stands alone.
		{name: "not logged in, secret in stderr is redacted", stream: notLoggedIn,
			extra: `echo "auth failed for key sk-ant-api03-abcdefghijklmnop and Bearer abc.def.ghijkl" >&2; exit 1`,
			want:  append([]string{"claude stderr: auth failed for key [REDACTED] and [REDACTED]"}, loginAdvice...), notWant: "abcdefghijklmnop"},
		{name: "not logged in, result text only", stream: []string{initLine, notLoggedIn[3]}, extra: "exit 1", want: loginAdvice},
		{name: "auth failure on the assistant event, no error result", stream: []string{initLine, notLoggedIn[2], resultLine},
			want: []string{"Claude Code is not logged in (claude said: (final text))", "claude auth login"}},
		{name: "auth failure on the assistant event, no result", stream: []string{initLine, notLoggedIn[2]}, extra: "exit 1",
			want: loginAdvice[:1]},
		{name: "other errors keep claude's text", stream: []string{initLine, assistantLine(`{"type":"text","text":"See the /login page."}`), strings.Replace(execErr[1], `"errors":[`, `"errors":["no /login here",`, 1)},
			want: []string{"no /login here; [ede_diagnostic]"}, notWant: "not logged in"},
		// G4: a missing or null list in system/init fails closed.
		{name: "init without tools key", stream: []string{strings.Replace(initLine, `"tools":[],`, `"available_tools":["Bash"],`, 1), statusLine}, extra: "sleep 30",
			want: []string{"refusing to run", `no "tools" list`}},
		{name: "init with null mcp_servers", stream: append([]string{strings.Replace(initLine, `"mcp_servers":[]`, `"mcp_servers":null`, 1)}, replyStream("ok")[1:]...),
			want: []string{"refusing to run", `no "mcp_servers" list`}},
		{name: "init without any list", stream: append([]string{`{"type":"system","subtype":"init","model":"x","tools":null}`}, replyStream("ok")[1:]...),
			want: []string{`no "tools", "mcp_servers", "plugins" list`}},
		{name: "api error status", stream: overloaded, want: []string{"HTTP 529", "API Error: 529 Overloaded"}, status: 529, retry: true},
		{name: "error subtype lists errors", stream: execErr, want: []string{"boom; {\"code\":\"x\"}"}},
		{name: "non-zero exit without result", stream: []string{initLine, statusLine}, extra: `printf 'fatal: \033[31mbad\033[0m thing\n' >&2; exit 3`,
			want: []string{"claude failed: exit status 3", "fatal: [31mbad[0m thing"}, notWant: "\x1b"},
		{name: "stream ended unexpectedly", stream: replyStream("partial")[:5], want: []string{"stream ended unexpectedly"}},
		{name: "good result but non-zero exit", stream: replyStream("ok"), extra: "echo crashed >&2; exit 2", want: []string{"exit status 2", "crashed"}},
		{name: "no init event", stream: replyStream("ok")[1:], want: []string{"no system/init event"}},
		{name: "own tools reported", stream: []string{strings.Replace(initLine, `"tools":[]`, `"tools":["Bash","Read"]`, 1), statusLine}, extra: "sleep 30",
			want: []string{"refusing to run", "tools [Bash Read]"}},
		{name: "mcp server and plugin reported", stream: []string{strings.Replace(strings.Replace(initLine,
			`"mcp_servers":[]`, `"mcp_servers":[{"name":"github","status":"connected"}]`, 1),
			`"plugins":[]`, `"plugins":[{"name":"leak-guard","path":"/x","source":"leak-guard@leak-guard"}]`, 1)}, extra: "sleep 30",
			want: []string{"MCP servers [github]", "plugins [leak-guard]"}},
		{name: "non-JSON output is ignored", stream: append([]string{"Warning: something", "[1,2]"}, replyStream("ok")...), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, tt.stream, tt.extra)
			start := time.Now()
			resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil)
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %v", d)
			}
			if tt.want == nil {
				if err != nil || resp == nil || resp.Message.Text() != "ok" {
					t.Fatalf("resp %+v err %v", resp, err)
				}
				return
			}
			if err == nil || resp != nil {
				t.Fatalf("want error, got resp %+v", resp)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if tt.notWant != "" && strings.Contains(err.Error(), tt.notWant) {
				t.Errorf("error %q contains %q", err, tt.notWant)
			}
			var apiErr *llm.APIError
			if errors.As(err, &apiErr) && (apiErr.Status != tt.status || apiErr.Retryable != tt.retry) {
				t.Errorf("status %d retryable %v", apiErr.Status, apiErr.Retryable)
			}
		})
	}
}

// G1(a): a NUL byte in the system prompt (say from a cloned repo's
// AGENTS.md) must not make exec fail; it reaches claude as U+FFFD.
func TestStreamSystemPromptWithNUL(t *testing.T) {
	f := newFake(t, replyStream("ok"), "")
	resp, err := f.provider(t, "", 0).Stream(context.Background(), llm.Request{
		System:   "hello\x00world",
		Messages: []llm.Message{llm.UserText("q")},
		Tools:    []llm.ToolSpec{{Name: "bash", Description: "Run\x00."}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "ok" {
		t.Errorf("resp %+v", resp)
	}
	got := f.read(t, "args")
	if !strings.Contains(got, "--system-prompt=hello\uFFFDworld\n") || !strings.Contains(got, "Run\uFFFD.") {
		t.Errorf("system prompt arg %q", got)
	}
	for _, a := range args("a\x00b", "m\x00") {
		if strings.ContainsRune(a, 0) {
			t.Errorf("argument %q holds a NUL", a)
		}
	}
}

func TestNewAndBasics(t *testing.T) {
	if _, err := New(llm.ProviderConfig{Name: "c", Extra: map[string]string{"claude_bin": filepath.Join(t.TempDir(), "nope")}}); err == nil {
		t.Error("missing binary accepted")
	}
	f := newFake(t, nil, "")
	if _, err := New(llm.ProviderConfig{Name: "c", Model: "--dangerously-skip-permissions", Extra: map[string]string{"claude_bin": f.bin}}); err == nil {
		t.Error("flag-like model accepted")
	}
	p := f.provider(t, "claude-opus-4-7[1m]", 0)
	if p.Name() != "claude-code" || p.Type() != "claude-cli" || p.Model() != "claude-opus-4-7[1m]" {
		t.Errorf("name %q type %q model %q", p.Name(), p.Type(), p.Model())
	}
	models, err := p.(llm.ModelLister).ListModels(context.Background())
	if err != nil || strings.Join(models, ",") != "opus,sonnet,haiku" {
		t.Errorf("models %v %v", models, err)
	}
	p.SetModel("-x")
	if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil); err == nil {
		t.Error("invalid model accepted by Stream")
	}
	p.SetModel("")
	if _, err := p.Stream(context.Background(), llm.Request{}, nil); err == nil {
		t.Error("empty conversation accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Stream(ctx, llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx: err = %v", err)
	}
	if DefaultModel != "" {
		t.Error("DefaultModel must be empty")
	}
}

func TestChildEnv(t *testing.T) {
	got := childEnv([]string{"PATH=/bin", "ANTHROPIC_API_KEY=sk-x", "CLAUDE_CODE_DISABLE_ATTACHMENTS=0", "HOME=/h", "NOEQUALS"}, 0)
	want := "PATH=/bin HOME=/h NOEQUALS CLAUDE_CODE_DISABLE_ATTACHMENTS=1 CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 " +
		"CLAUDE_CODE_DISABLE_CLAUDE_MDS=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 ENABLE_CLAUDEAI_MCP_SERVERS=false"
	if strings.Join(got, " ") != want {
		t.Errorf("childEnv = %q", got)
	}
}

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 8}
	tb.Write([]byte("0123456789"))
	tb.Write([]byte("ab"))
	if got := tb.String(); got != "456789ab" {
		t.Errorf("tail %q", got)
	}
	tb = &tailBuffer{max: 7}
	tb.Write([]byte("xxไทย\x1b[2J\r\n")) // the cut splits a Thai character
	if got := tb.String(); got != "[2J\n" {
		t.Errorf("tail %q", got)
	}
}
