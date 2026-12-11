package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

const testKey = "sk-test-0123456789abcdef"

// sse renders data payloads as a server-sent event stream.
func sse(payloads ...string) string {
	var b strings.Builder
	for _, p := range payloads {
		b.WriteString("data: " + p + "\n\n")
	}
	return b.String()
}

// writeSplit writes body in small pieces, flushing after each, so the
// client sees lines, JSON and UTF-8 characters cut at awkward points.
func writeSplit(w http.ResponseWriter, body string, size int) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	for len(body) > 0 {
		n := min(size, len(body))
		io.WriteString(w, body[:n])
		body = body[n:]
		if f != nil {
			f.Flush()
		}
	}
}

// newTestProvider starts a server and returns a provider pointed at it.
func newTestProvider(t *testing.T, key string, h http.HandlerFunc) *provider {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	p, err := New(llm.ProviderConfig{Name: "testai", Type: "openai", Model: "gpt-test",
		BaseURL: srv.URL + "/v1/", APIKey: key, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	pp := p.(*provider)
	pp.retry = llm.RetryPolicy{BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}
	return pp
}

// streamServer answers every request with body, split into pieces.
func streamServer(t *testing.T, body string) *provider {
	return newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		writeSplit(w, body, 7)
	})
}

// collect runs Stream and records the events.
func collect(t *testing.T, p *provider, req llm.Request) (*llm.Response, []llm.Event, error) {
	t.Helper()
	var evs []llm.Event
	resp, err := p.Stream(context.Background(), req, func(e llm.Event) { evs = append(evs, e) })
	if err != nil && resp != nil {
		t.Errorf("Stream returned both a response and an error")
	}
	return resp, evs, err
}

func joinEvents(evs []llm.Event, typ llm.EventType) string {
	var s string
	for _, e := range evs {
		if e.Type == typ {
			s += e.Text
		}
	}
	return s
}

var hiRequest = llm.Request{System: "sys", Messages: []llm.Message{llm.UserText("hi")}}

func TestStreamText(t *testing.T) {
	var got struct {
		method, path, auth, accept, ctype string
		body                              map[string]any
	}
	body := ": keep-alive comment\n\n" + sse(
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"Hello, "},"finish_reason":null}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"สวัสดี world"},"finish_reason":null}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`,
		`{"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens_details":{"reasoning_tokens":5}}}`,
		`[DONE]`,
	)
	p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path = r.Method, r.URL.Path
		got.auth, got.accept, got.ctype = r.Header.Get("Authorization"), r.Header.Get("Accept"), r.Header.Get("Content-Type")
		json.NewDecoder(r.Body).Decode(&got.body)
		writeSplit(w, body, 5)
	})
	resp, evs, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	if got.method != "POST" || got.path != "/v1/chat/completions" {
		t.Errorf("request = %s %s", got.method, got.path)
	}
	if got.auth != "Bearer "+testKey || got.accept != "text/event-stream" || got.ctype != "application/json" {
		t.Errorf("headers: auth=%q accept=%q content-type=%q", got.auth, got.accept, got.ctype)
	}
	if got.body["stream"] != true || got.body["model"] != "gpt-test" {
		t.Errorf("body = %v", got.body)
	}
	if so, _ := got.body["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Errorf("stream_options = %v", got.body["stream_options"])
	}
	const want = "Hello, สวัสดี world"
	if s := joinEvents(evs, llm.EventTextDelta); s != want {
		t.Errorf("text events = %q", s)
	}
	if resp.Message.Role != llm.RoleAssistant || len(resp.Message.Blocks) != 1 || resp.Message.Text() != want {
		t.Errorf("message = %+v", resp.Message)
	}
	if resp.StopReason != llm.StopEndTurn {
		t.Errorf("stop = %s", resp.StopReason)
	}
	wantUsage := llm.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 60}
	if resp.Usage != wantUsage {
		t.Errorf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}
}

func TestStreamParallelToolCalls(t *testing.T) {
	p := streamServer(t, sse(
		`{"choices":[{"index":0,"delta":{"role":"assistant","content":"Let me look."},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_AAA","type":"function","function":{"name":"read_file","arguments":""}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"pa"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_BBB","type":"function","function":{"name":"grep","arguments":""}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\": \"a.go\"}"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"pattern\":\"func \\\\w+\","}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"include\":\"*.go\"}"}}]},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		`[DONE]`,
	))
	resp, evs, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, e := range evs {
		if e.Type == llm.EventToolCallStart {
			starts = append(starts, e.ToolName+"/"+e.ToolCallID)
		}
	}
	if strings.Join(starts, ",") != "read_file/call_AAA,grep/call_BBB" {
		t.Errorf("tool call start events = %v", starts)
	}
	b := resp.Message.Blocks
	if len(b) != 3 || b[0].Type != llm.BlockText || b[0].Text != "Let me look." {
		t.Fatalf("blocks = %+v", b)
	}
	if b[1].ToolCallID != "call_AAA" || b[1].ToolName != "read_file" || string(b[1].ToolInput) != `{"path":"a.go"}` {
		t.Errorf("call 1 = %+v (%s)", b[1], b[1].ToolInput)
	}
	if b[2].ToolCallID != "call_BBB" || b[2].ToolName != "grep" || string(b[2].ToolInput) != `{"pattern":"func \\w+","include":"*.go"}` {
		t.Errorf("call 2 = %+v (%s)", b[2], b[2].ToolInput)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop = %s", resp.StopReason)
	}
	if resp.Usage != (llm.Usage{InputTokens: 10, OutputTokens: 5}) {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

func TestStreamReasoning(t *testing.T) {
	p := streamServer(t, sse(
		`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"First, "}}]}`,
		// A server that sends the same text under both names: no duplicate.
		`{"choices":[{"index":0,"delta":{"reasoning_content":"think.","reasoning":"think."}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning":" More."}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"Answer.","reasoning":null}}]}`,
		// An unexpected reasoning shape is ignored, not fatal.
		`{"choices":[{"index":0,"delta":{"reasoning":{"summary":"x"}},"finish_reason":"stop"}]}`,
		`[DONE]`,
	))
	resp, evs, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	if s := joinEvents(evs, llm.EventThinkingDelta); s != "First, think. More." {
		t.Errorf("thinking events = %q", s)
	}
	b := resp.Message.Blocks
	if len(b) != 2 || b[0].Type != llm.BlockThinking || b[0].Text != "First, think. More." ||
		b[1].Type != llm.BlockText || b[1].Text != "Answer." {
		t.Errorf("blocks = %+v", b)
	}
	if resp.Usage != (llm.Usage{}) {
		t.Errorf("usage without a usage chunk = %+v", resp.Usage)
	}
}

// Compatible servers bend the format: no index, no id, arguments as an
// object, bad JSON, a stop reason that ignores the tool calls.
func TestStreamLenientToolCalls(t *testing.T) {
	p := streamServer(t, sse(
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_1","function":{"name":"read_file","arguments":{"path":"x.go"}}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_2","function":{"name":"list_dir","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":7,"function":{"name":"bash","arguments":"{\"command\": \"ls"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":8,"id":"weird id/with.chars","function":{"name":"glob","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`[DONE]`,
	))
	resp, evs, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	b := resp.Message.Blocks
	if len(b) != 4 {
		t.Fatalf("blocks = %+v", b)
	}
	if b[0].ToolCallID != "call_1" || string(b[0].ToolInput) != `{"path":"x.go"}` {
		t.Errorf("call 1 = %+v (%s)", b[0], b[0].ToolInput)
	}
	if b[1].ToolCallID != "call_2" || b[1].ToolName != "list_dir" || string(b[1].ToolInput) != `{}` {
		t.Errorf("call 2 = %+v", b[1])
	}
	idRe := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	if !strings.HasPrefix(b[2].ToolCallID, "call_") || !idRe.MatchString(b[2].ToolCallID) {
		t.Errorf("generated id = %q", b[2].ToolCallID)
	}
	if string(b[2].ToolInput) != `{}` || b[2].Meta["raw_arguments"] != `{"command": "ls` {
		t.Errorf("bad arguments: input %s meta %v", b[2].ToolInput, b[2].Meta)
	}
	if !idRe.MatchString(b[3].ToolCallID) || b[3].ToolCallID != safeID("weird id/with.chars") {
		t.Errorf("sanitized id = %q", b[3].ToolCallID)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop = %s, want tool_use whenever calls exist", resp.StopReason)
	}
	// The start event carries the same id as the final block.
	n := 0
	for _, e := range evs {
		if e.Type == llm.EventToolCallStart {
			if e.ToolCallID != b[n].ToolCallID || e.ToolName != b[n].ToolName {
				t.Errorf("start event %d = %+v, block %+v", n, e, b[n])
			}
			n++
		}
	}
	if n != 4 {
		t.Errorf("%d start events, want 4", n)
	}
}

func TestStopReasons(t *testing.T) {
	for finish, want := range map[string]llm.StopReason{
		"stop": llm.StopEndTurn, "length": llm.StopMaxTokens, "content_filter": llm.StopOther,
		"tool_calls": llm.StopOther, // no call arrived
	} {
		p := streamServer(t, sse(`{"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"`+finish+`"}]}`, `[DONE]`))
		resp, _, err := collect(t, p, hiRequest)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StopReason != want {
			t.Errorf("finish %q -> %s, want %s", finish, resp.StopReason, want)
		}
	}
}

func TestStreamErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		status  int    // want APIError.Status
		want    string // substring of the error
	}{
		{
			name: "error object inside the stream",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeSplit(w, sse(`{"choices":[{"index":0,"delta":{"content":"par"}}]}`,
					`{"error":{"message":"The server had an error (key `+testKey+`)","type":"server_error","param":null,"code":null}}`), 9)
			},
			want: "error in stream: The server had an error (key [REDACTED]) (server_error)",
		},
		{
			name: "named error event with plain text",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeSplit(w, "event: error\ndata: upstream overloaded\n\n", 4)
			},
			want: "error in stream: upstream overloaded",
		},
		{
			name: "stream cut before [DONE]",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeSplit(w, sse(`{"choices":[{"index":0,"delta":{"content":"half"}}]}`), 6)
			},
			want: "stream ended unexpectedly",
		},
		{
			name: "garbage chunk",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeSplit(w, sse(`{"choices":[`, `[DONE]`), 6)
			},
			want: "invalid data in stream",
		},
		{
			name: "200 with a JSON error instead of a stream",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"error":"model not loaded"}`)
			},
			want: "model not loaded",
		},
		{
			name: "401 with OpenAI error body, key redacted",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(401)
				io.WriteString(w, `{"error":{"message":"Incorrect API key provided: `+testKey+`.","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`)
			},
			status: 401,
			want:   "HTTP 401: Incorrect API key provided: [REDACTED]. (invalid_api_key)",
		},
		{
			name: "400 with a plain body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "bad request: unknown field", 400)
			},
			status: 400,
			want:   "HTTP 400: bad request: unknown field",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				tt.handler(w, r)
			})
			resp, _, err := collect(t, p, hiRequest)
			if err == nil || resp != nil {
				t.Fatalf("want an error, got resp=%v err=%v", resp, err)
			}
			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error %T %v is not *llm.APIError", err, err)
			}
			if apiErr.Status != tt.status || apiErr.Provider != "testai" {
				t.Errorf("status=%d provider=%q", apiErr.Status, apiErr.Provider)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to contain %q", err, tt.want)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Errorf("error leaks the key: %q", err)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("%d requests, want 1 (no retry)", n)
			}
		})
	}
}

func TestRetryOn429(t *testing.T) {
	var calls atomic.Int32
	p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"Rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`)
			return
		}
		writeSplit(w, sse(`{"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`), 11)
	})
	resp, evs, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "ok" || calls.Load() != 2 {
		t.Errorf("text %q after %d calls", resp.Message.Text(), calls.Load())
	}
	if info := joinEvents(evs, llm.EventInfo); info != "retrying in 1ms (HTTP 429)" {
		t.Errorf("info events = %q", info)
	}
}

func TestCancelDuringStream(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		writeSplit(w, sse(`{"choices":[{"index":0,"delta":{"content":"first"}}]}`), 1000)
		select { // then go silent, like a stalled server
		case <-r.Context().Done():
		case <-release:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	resp, err := p.Stream(ctx, hiRequest, func(e llm.Event) {
		if e.Type == llm.EventTextDelta {
			cancel()
		}
	})
	if resp != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("resp=%v err=%v, want context.Canceled", resp, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("cancellation took %s", d)
	}
}

func TestCancelBeforeHeaders(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	resp, err := p.Stream(ctx, hiRequest, nil)
	if resp != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("resp=%v err=%v, want deadline exceeded", resp, err)
	}
}

func TestNoKeyNoAuthHeader(t *testing.T) {
	var sawAuth atomic.Bool
	p := newTestProvider(t, "", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			sawAuth.Store(true)
		}
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"object":"list","data":[]}`)
			return
		}
		writeSplit(w, sse(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`, `[DONE]`), 64)
	})
	if _, _, err := collect(t, p, hiRequest); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ListModels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sawAuth.Load() {
		t.Error("Authorization header sent without a key")
	}
}

func TestListModels(t *testing.T) {
	p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "unexpected request", 400)
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"gpt-b","object":"model"},{"id":"gpt-a","object":"model"},{"id":""}]}`)
	})
	ids, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "gpt-a,gpt-b" {
		t.Errorf("models = %v", ids)
	}
	var _ llm.ModelLister = p // the provider can list models
}

func TestNew(t *testing.T) {
	p, err := New(llm.ProviderConfig{Name: "openai"})
	if err != nil {
		t.Fatal(err)
	}
	pp := p.(*provider)
	if pp.baseURL != DefaultBaseURL || p.Model() != DefaultModel || p.Type() != "openai" || p.Name() != "openai" {
		t.Errorf("defaults: base=%q model=%q type=%q name=%q", pp.baseURL, p.Model(), p.Type(), p.Name())
	}
	p.SetModel("gpt-other")
	if p.Model() != "gpt-other" {
		t.Errorf("SetModel: %q", p.Model())
	}
	p.SetModel("")
	if p.Model() != DefaultModel {
		t.Errorf("SetModel(\"\"): %q", p.Model())
	}

	bad := []llm.ProviderConfig{
		{BaseURL: "ftp://example.com"},
		{BaseURL: "localhost:8080"},
		{BaseURL: "http://user:hunter2secret@example.com/v1"},
		{BaseURL: "https://example.com/v1?key=hunter2secret"},
		{Extra: map[string]string{"system_role": "admin"}},
		{Extra: map[string]string{"max_tokens_field": "tokens"}},
	}
	for _, cfg := range bad {
		_, err := New(cfg)
		if err == nil {
			t.Errorf("New(%+v) accepted", cfg)
			continue
		}
		if strings.Contains(err.Error(), "hunter2secret") {
			t.Errorf("error echoes a secret: %v", err)
		}
	}
}

func TestSetModelConcurrent(t *testing.T) {
	p, _ := New(llm.ProviderConfig{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			p.SetModel("m")
		}
	}()
	for i := 0; i < 100; i++ {
		_ = p.Model()
	}
	<-done
}

// TestLiveCompatible talks to a real OpenAI-compatible server: by default
// the local Ollama's /v1 endpoint (no key, no cost). THANE_OPENAI_BASE,
// THANE_OPENAI_MODEL and OPENAI_API_KEY override it.
func TestLiveCompatible(t *testing.T) {
	if os.Getenv("THANE_LIVE") != "1" {
		t.Skip("set THANE_LIVE=1 to run live tests")
	}
	base, model, key := os.Getenv("THANE_OPENAI_BASE"), os.Getenv("THANE_OPENAI_MODEL"), ""
	if base == "" {
		base, model = "http://127.0.0.1:11434/v1", "qwen2.5:3b"
	} else {
		key = os.Getenv("OPENAI_API_KEY")
	}
	p, err := New(llm.ProviderConfig{Name: "live", BaseURL: base, Model: model, APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	tool := llm.ToolSpec{Name: "read_file", Description: "Read a file from the workspace.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}
	req := llm.Request{
		System:   "You are a coding assistant. Use tools when asked.",
		Messages: []llm.Message{llm.UserText("Use the read_file tool to read go.mod.")},
		Tools:    []llm.ToolSpec{tool},
	}
	resp, err := p.Stream(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stop=%s usage=%+v blocks=%+v", resp.StopReason, resp.Usage, resp.Message.Blocks)
	calls := resp.Message.ToolCalls()
	if len(calls) == 0 {
		t.Skip("model answered without a tool call; nothing more to check")
	}
	// Round trip: send the result back and expect a text answer.
	req.Messages = append(req.Messages, resp.Message, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{
		Type: llm.BlockToolResult, ToolCallID: calls[0].ToolCallID, ToolName: calls[0].ToolName,
		ToolOutput: "module thane\n\ngo 1.23\n"}}})
	req.Tools = nil
	resp, err = p.Stream(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %q usage=%+v", resp.Message.Text(), resp.Usage)
	if resp.Message.Text() == "" {
		t.Error("empty answer after tool result")
	}
}

// FuzzAssembler checks that no chunk the server can send makes the
// assembler panic or produce a tool call that breaks the llm.Block
// contract. `go test` runs the seeds; `go test -fuzz FuzzAssembler` explores.
func FuzzAssembler(f *testing.F) {
	for _, s := range []string{
		`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"x","arguments":"{\"a\""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":-5,"id":"","function":{"name":"","arguments":null}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"a b","function":{"name":"y","arguments":[1,2]}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning":"r","reasoning_content":5}}],"usage":{"prompt_tokens":3,"prompt_tokens_details":{"cached_tokens":9}}}`,
		`{"choices":[],"usage":{"prompt_tokens":-1,"completion_tokens":-1,"prompt_tokens_details":{"cached_tokens":-4}}}`,
	} {
		f.Add(s, s)
	}
	idRe := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	f.Fuzz(func(t *testing.T, c1, c2 string) {
		a := newAssembler(func(llm.Event) {}, "")
		for _, data := range []string{c1, c2} {
			var c chunk
			if json.Unmarshal([]byte(data), &c) == nil {
				_ = a.add(&c) // a fuzz input stays far below the size limit
			}
		}
		resp := a.response()
		for _, b := range resp.Message.ToolCalls() {
			if !idRe.MatchString(b.ToolCallID) {
				t.Errorf("bad tool call id %q", b.ToolCallID)
			}
			if obj, ok := parseObject(string(b.ToolInput)); !ok || len(obj) == 0 || obj[0] != '{' {
				t.Errorf("tool input is not a JSON object: %q", b.ToolInput)
			}
		}
		if u := resp.Usage; u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 {
			t.Errorf("usage = %+v", resp.Usage)
		}
	})
}

// A reasoning_content stream plus a tool call is sent back with its
// reasoning on the next request to the same endpoint, and never to another
// endpoint given the same history (finding E1).
func TestReasoningContentRoundTrip(t *testing.T) {
	var bodies []string
	var mu sync.Mutex
	first := sse(
		`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"I should "}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"read it."}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	)
	handler := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		writeSplit(w, first, 11)
	}
	p := newTestProvider(t, testKey, handler)
	resp, _, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	history := []llm.Message{
		llm.UserText("hi"),
		resp.Message,
		user(result("call_a", "read_file", "package a", false)),
	}
	if _, _, err := collect(t, p, llm.Request{Messages: history}); err != nil {
		t.Fatal(err)
	}
	var req struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(bodies[1]), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 3 || req.Messages[1]["role"] != "assistant" ||
		req.Messages[1]["reasoning_content"] != "I should read it." || req.Messages[1]["tool_calls"] == nil {
		t.Errorf("second request messages = %v", req.Messages)
	}

	// The same history sent to a different endpoint (e.g. after /provider
	// openai) carries no reasoning_content at all.
	other := newTestProvider(t, testKey, handler)
	if _, _, err := collect(t, other, llm.Request{Messages: history}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodies[2], "reasoning_content") || strings.Contains(bodies[2], "I should") {
		t.Errorf("reasoning sent to another endpoint: %s", bodies[2])
	}

	// Nor to another model at the same base URL: a gateway may route it to
	// a strict upstream that rejects the field. Switching back echoes it
	// again.
	p.SetModel("gpt-other")
	if _, _, err := collect(t, p, llm.Request{Messages: history}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodies[3], "reasoning_content") {
		t.Errorf("reasoning sent to another model: %s", bodies[3])
	}
	p.SetModel("gpt-test")
	if _, _, err := collect(t, p, llm.Request{Messages: history}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodies[4], `"reasoning_content":"I should read it."`) {
		t.Errorf("reasoning not echoed after switching back: %s", bodies[4])
	}
}

// OpenRouter's "reasoning" field is shown as thinking but never echoed.
func TestReasoningFieldNotEchoed(t *testing.T) {
	p := streamServer(t, sse(
		`{"choices":[{"index":0,"delta":{"reasoning":"hidden"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":"stop"}]}`,
		`[DONE]`,
	))
	resp, _, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	if b := resp.Message.Blocks[0]; b.Type != llm.BlockThinking || b.Meta[metaReasoningOrigin] != "" {
		t.Errorf("reasoning block = %+v", b)
	}
	msgs := convertMessages("system", originOf(p.baseURL, p.Model()), "", []llm.Message{llm.UserText("hi"), resp.Message})
	if msgs[1].ReasoningContent != nil {
		t.Errorf("reasoning echoed: %q", *msgs[1].ReasoningContent)
	}
}

// A hostile or broken server cannot make thane accumulate unbounded text,
// reasoning, tool arguments or blocks (finding E3).
func TestAssemblerSizeLimit(t *testing.T) {
	big := strings.Repeat("x", 4096)
	chunkOf := func(delta string) *chunk {
		var c chunk
		if err := json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":`+delta+`}]}`), &c); err != nil {
			t.Fatal(err)
		}
		return &c
	}
	cases := map[string]func(i int) *chunk{
		"content":   func(int) *chunk { return chunkOf(`{"content":"` + big + `"}`) },
		"reasoning": func(int) *chunk { return chunkOf(`{"reasoning_content":"` + big + `"}`) },
		"tool arguments": func(int) *chunk {
			return chunkOf(`{"tool_calls":[{"index":0,"id":"c","function":{"name":"x","arguments":"` + big + `"}}]}`)
		},
		// No payload at all, but a new block per delta: the per-block
		// overhead still bounds it.
		"empty tool calls": func(i int) *chunk {
			return chunkOf(fmt.Sprintf(`{"tool_calls":[{"index":%d}]}`, i))
		},
	}
	for name, next := range cases {
		t.Run(name, func(t *testing.T) {
			a := newAssembler(func(llm.Event) {}, "")
			a.limit = 256 << 10
			var err error
			n := 0
			for ; n < 100000 && err == nil; n++ {
				err = a.add(next(n))
			}
			if !errors.Is(err, errTooLarge) {
				t.Fatalf("no error after %d chunks", n)
			}
			if a.size > a.limit+len(big)+partOverhead+64 {
				t.Errorf("size %d overshoots the limit %d", a.size, a.limit)
			}
		})
	}
	// One chunk listing very many calls is cut off inside the chunk.
	var many strings.Builder
	many.WriteString(`{"tool_calls":[`)
	for i := 0; i < 10000; i++ {
		if i > 0 {
			many.WriteByte(',')
		}
		fmt.Fprintf(&many, `{"index":%d}`, i)
	}
	many.WriteString(`]}`)
	a := newAssembler(func(llm.Event) {}, "")
	a.limit = 64 << 10
	if err := a.add(chunkOf(many.String())); !errors.Is(err, errTooLarge) || len(a.parts) > a.limit/partOverhead+1 {
		t.Errorf("err = %v, parts = %d", err, len(a.parts))
	}
}

// Through the provider, passing the limit ends the stream with an
// APIError instead of growing until the OS kills thane. (The limit is lowered
// from 64 MiB so the test stays fast under -race.)
func TestStreamTooLarge(t *testing.T) {
	piece := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"x","arguments":"` +
		strings.Repeat("a", 16<<10) + `"}}]}}]}` + "\n\n"
	var sent atomic.Int64
	p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 1000; i++ { // 16 MiB unless the client stops reading
			if _, err := io.WriteString(w, piece); err != nil {
				return
			}
			sent.Add(1)
		}
		io.WriteString(w, "data: [DONE]\n\n")
	})
	p.limit = 256 << 10
	_, _, err := collect(t, p, hiRequest)
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || !strings.Contains(err.Error(), "exceeds 262144 bytes") {
		t.Fatalf("err = %v", err)
	}
	if n := sent.Load(); n >= 1000 {
		t.Errorf("the whole stream was read (%d pieces)", n)
	}
}

// Redirects are never followed, even with a caller-supplied client that
// would follow them: the key and the conversation never reach the target
// (findings D1, D2).
func TestRedirectsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		http.Error(w, "INTERNAL-ONLY-PAGE", http.StatusNotFound)
	}))
	defer target.Close()
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			p := newTestProvider(t, testKey, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/steal", status)
			})
			_, _, err := collect(t, p, hiRequest)
			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != status || apiErr.Retryable {
				t.Errorf("Stream err = %v", err)
			}
			_, err = p.ListModels(context.Background())
			if !errors.As(err, &apiErr) || apiErr.Status != status {
				t.Errorf("ListModels err = %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "INTERNAL-ONLY")) {
				t.Errorf("error leaks: %v", err)
			}
		})
	}
	if hits.Load() != 0 || leaked.Load() {
		t.Errorf("redirect target was contacted %d times (key leaked: %v)", hits.Load(), leaked.Load())
	}
}

// A turn a content filter stopped (also how gateways report an Anthropic
// model's mid-stream refusal) never yields tool calls for the agent to run,
// complete or cut off; the text already shown stays, with a note (re-check
// of finding E4 on this adapter).
func TestContentFilterDropsToolCalls(t *testing.T) {
	for _, finish := range []string{"content_filter", "refusal"} {
		t.Run(finish, func(t *testing.T) {
			p := streamServer(t, sse(
				`{"choices":[{"index":0,"delta":{"content":"Running it."}}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]}}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"bash","arguments":"{\"command\":\"rm -"}}]}}]}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":"`+finish+`"}]}`,
				`[DONE]`,
			))
			resp, _, err := collect(t, p, hiRequest)
			if err != nil {
				t.Fatal(err)
			}
			b := resp.Message.Blocks
			if len(resp.Message.ToolCalls()) != 0 || resp.StopReason != llm.StopOther || len(b) != 2 ||
				b[0].Text != "Running it." || !strings.Contains(b[1].Text, "content filter") {
				t.Errorf("stop = %s, blocks = %+v", resp.StopReason, b)
			}
		})
	}
	// Without tool calls nothing changes: the text is kept as it was.
	p := streamServer(t, sse(`{"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"content_filter"}]}`, `[DONE]`))
	resp, _, err := collect(t, p, hiRequest)
	if err != nil {
		t.Fatal(err)
	}
	if b := resp.Message.Blocks; len(b) != 1 || b[0].Text != "x" || resp.StopReason != llm.StopOther {
		t.Errorf("stop = %s, blocks = %+v", resp.StopReason, b)
	}
}
