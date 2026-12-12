package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// newTestProvider builds a provider for url with fast retries.
func newTestProvider(t *testing.T, cfg llm.ProviderConfig) *provider {
	t.Helper()
	if cfg.Name == "" {
		cfg.Name = "ollama"
	}
	cfg.Type = "ollama"
	pr, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := pr.(*provider)
	p.retry = llm.RetryPolicy{MaxRetries: 2, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}
	return p
}

// writeSplit writes s in pieces of n bytes, flushing after each, so the
// client sees lines split at awkward points.
func writeSplit(w http.ResponseWriter, s string, n int) {
	f, _ := w.(http.Flusher)
	for len(s) > 0 {
		k := min(n, len(s))
		io.WriteString(w, s[:k])
		if f != nil {
			f.Flush()
		}
		s = s[k:]
	}
}

// chatServer answers /api/chat with the given NDJSON lines (split every 7
// bytes) and records the last request body.
type chatServer struct {
	*httptest.Server
	body   atomic.Value // []byte
	header atomic.Value // http.Header
	chats  atomic.Int32
	tags   atomic.Int32
}

func newChatServer(t *testing.T, lines ...string) *chatServer {
	t.Helper()
	cs := &chatServer{}
	cs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" || r.Method != http.MethodPost {
			http.Error(w, `{"error":"unexpected request"}`, http.StatusTeapot)
			return
		}
		cs.chats.Add(1)
		b, _ := io.ReadAll(r.Body)
		cs.body.Store(b)
		cs.header.Store(r.Header.Clone())
		w.Header().Set("Content-Type", "application/x-ndjson")
		writeSplit(w, strings.Join(lines, "\n")+"\n", 7)
	}))
	t.Cleanup(cs.Close)
	return cs
}

func (cs *chatServer) request(t *testing.T) map[string]any {
	t.Helper()
	b, _ := cs.body.Load().([]byte)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("request body is not JSON: %v\n%s", err, b)
	}
	return m
}

type recorder struct{ events []llm.Event }

func (r *recorder) on(e llm.Event) { r.events = append(r.events, e) }

func (r *recorder) text(typ llm.EventType) string {
	var sb strings.Builder
	for _, e := range r.events {
		if e.Type == typ {
			sb.WriteString(e.Text)
		}
	}
	return sb.String()
}

func (r *recorder) starts() []string {
	var out []string
	for _, e := range r.events {
		if e.Type == llm.EventToolCallStart {
			out = append(out, e.ToolName+"/"+e.ToolCallID)
		}
	}
	return out
}

var weatherTool = llm.ToolSpec{
	Name:        "get_weather",
	Description: "Get the weather for a city",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
}

func TestStreamTextAndThinking(t *testing.T) {
	cs := newChatServer(t,
		`{"model":"m","message":{"role":"assistant","content":"","thinking":"Let me "},"done":false}`,
		`{"model":"m","message":{"role":"assistant","content":"","thinking":"think."},"done":false}`,
		`{"model":"m","message":{"role":"assistant","content":"Hello"},"done":false}`,
		`{"model":"m","message":{"role":"assistant","content":", สวัสดี"},"done":false}`,
		`{"model":"m","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","total_duration":1,"prompt_eval_count":24,"prompt_eval_cached_count":18,"eval_count":7}`,
	)
	p := newTestProvider(t, llm.ProviderConfig{Model: "qwen2.5:3b", BaseURL: cs.URL + "/"})
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{System: "be brief", Messages: []llm.Message{llm.UserText("hi")}}, rec.on)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if got := rec.text(llm.EventTextDelta); got != "Hello, สวัสดี" {
		t.Errorf("text deltas = %q", got)
	}
	if got := rec.text(llm.EventThinkingDelta); got != "Let me think." {
		t.Errorf("thinking deltas = %q", got)
	}
	b := resp.Message.Blocks
	if len(b) != 2 || b[0].Type != llm.BlockThinking || b[0].Text != "Let me think." || b[0].Meta[metaThinking] != "1" ||
		b[1].Type != llm.BlockText || b[1].Text != "Hello, สวัสดี" {
		t.Errorf("blocks = %+v", b)
	}
	if resp.Message.Role != llm.RoleAssistant || resp.StopReason != llm.StopEndTurn {
		t.Errorf("role/stop = %s/%s", resp.Message.Role, resp.StopReason)
	}
	if want := (llm.Usage{InputTokens: 24, OutputTokens: 7, CacheReadTokens: 18}); resp.Usage != want {
		t.Errorf("usage = %+v, want %+v", resp.Usage, want)
	}

	req := cs.request(t)
	if req["model"] != "qwen2.5:3b" || req["stream"] != true {
		t.Errorf("model/stream = %v/%v", req["model"], req["stream"])
	}
	if _, ok := req["think"]; ok {
		t.Errorf("think sent although not configured")
	}
	if _, ok := req["tools"]; ok {
		t.Errorf("tools sent although none offered")
	}
	opts, _ := req["options"].(map[string]any)
	if opts["num_ctx"] != float64(16384) {
		t.Errorf("num_ctx = %v, want 16384", opts["num_ctx"])
	}
	if _, ok := opts["num_predict"]; ok {
		t.Errorf("num_predict sent although no limit set")
	}
	msgs, _ := json.Marshal(req["messages"])
	if string(msgs) != `[{"content":"be brief","role":"system"},{"content":"hi","role":"user"}]` {
		t.Errorf("messages = %s", msgs)
	}
	if h, _ := cs.header.Load().(http.Header); h.Get("Authorization") != "" {
		t.Errorf("Authorization header sent without a key")
	}
}

func TestStreamNativeToolCalls(t *testing.T) {
	cs := newChatServer(t,
		`{"message":{"role":"assistant","content":"Let me look."},"done":false}`,
		`{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_ybjvtxkd","function":{"index":0,"name":"get_weather","arguments":{"city":"Tokyo"}}}]},"done":false}`,
		`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"index":1,"name":"get_weather","arguments":"not json"}},{"id":"bad id!","function":{"name":"get_weather","arguments":"{\"city\":\"Oslo\"}"}}]},"done":false}`,
		`{"message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":154,"eval_count":21}`,
	)
	p := newTestProvider(t, llm.ProviderConfig{Model: "qwen2.5:3b", BaseURL: cs.URL})
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("weather?")},
		Tools: []llm.ToolSpec{weatherTool}}, rec.on)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop = %s, want tool_use", resp.StopReason)
	}
	if got := rec.text(llm.EventTextDelta); got != "Let me look." {
		t.Errorf("text = %q", got)
	}
	// The server's valid id is kept; a missing or invalid one is replaced
	// by a random id (unique across the whole history, not call_<n>).
	calls := resp.Message.ToolCalls()
	if len(calls) != 3 {
		t.Fatalf("calls = %+v", calls)
	}
	if calls[0].ToolCallID != "call_ybjvtxkd" || !generatedID.MatchString(calls[1].ToolCallID) ||
		!generatedID.MatchString(calls[2].ToolCallID) || calls[1].ToolCallID == calls[2].ToolCallID {
		t.Errorf("ids = %q %q %q", calls[0].ToolCallID, calls[1].ToolCallID, calls[2].ToolCallID)
	}
	wantStarts := []string{"get_weather/" + calls[0].ToolCallID, "get_weather/" + calls[1].ToolCallID, "get_weather/" + calls[2].ToolCallID}
	if got := rec.starts(); strings.Join(got, ",") != strings.Join(wantStarts, ",") {
		t.Errorf("tool starts = %v, want %v", got, wantStarts)
	}
	if string(calls[0].ToolInput) != `{"city":"Tokyo"}` || calls[0].Meta != nil {
		t.Errorf("call 0 = %+v", calls[0])
	}
	if string(calls[1].ToolInput) != `{}` || calls[1].Meta["raw_arguments"] != "not json" {
		t.Errorf("call 1 = %+v (unparsable arguments must give {} and raw_arguments)", calls[1])
	}
	if string(calls[2].ToolInput) != `{"city":"Oslo"}` {
		t.Errorf("call 2 = %+v (string-encoded object arguments)", calls[2])
	}
	if resp.Message.Blocks[0].Text != "Let me look." {
		t.Errorf("first block = %+v", resp.Message.Blocks[0])
	}
	tools, _ := json.Marshal(cs.request(t)["tools"])
	want := `[{"function":{"description":"Get the weather for a city","name":"get_weather","parameters":{"properties":{"city":{"type":"string"}},"required":["city"],"type":"object"}},"type":"function"}]`
	if string(tools) != want {
		t.Errorf("tools = %s\nwant    %s", tools, want)
	}
}

func TestStopReasons(t *testing.T) {
	for reason, want := range map[string]llm.StopReason{
		"stop": llm.StopEndTurn, "": llm.StopEndTurn, "length": llm.StopMaxTokens, "unload": llm.StopOther,
	} {
		cs := newChatServer(t,
			`{"message":{"role":"assistant","content":"x"},"done":false}`,
			`{"message":{"role":"assistant","content":""},"done":true,"done_reason":"`+reason+`"}`)
		p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: cs.URL})
		resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
		if err != nil {
			t.Fatalf("%q: %v", reason, err)
		}
		if resp.StopReason != want {
			t.Errorf("done_reason %q: stop = %s, want %s", reason, resp.StopReason, want)
		}
	}
}

func TestErrorMidStream(t *testing.T) {
	cs := newChatServer(t,
		`{"message":{"role":"assistant","content":"Hel"},"done":false}`,
		`{"error":"model runner has unexpectedly stopped"}`)
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: cs.URL})
	resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	var ae *llm.APIError
	if !errors.As(err, &ae) || !strings.Contains(ae.Message, "unexpectedly stopped") || resp != nil {
		t.Fatalf("got resp=%v err=%v, want *llm.APIError", resp, err)
	}
}

func TestStreamEndsWithoutDone(t *testing.T) {
	cs := newChatServer(t, `{"message":{"role":"assistant","content":"Hel"},"done":false}`)
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: cs.URL})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "stream ended unexpectedly") {
		t.Fatalf("err = %v", err)
	}
}

func TestMalformedLine(t *testing.T) {
	cs := newChatServer(t, `{"message":`, `{"done":true}`)
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: cs.URL})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("err = %v", err)
	}
}

// statusServer answers every request with status and body.
func statusServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTPErrors(t *testing.T) {
	cases := []struct {
		name, model, body string
		status            int
		tools             bool
		want              []string
	}{
		{"model not found", "nope:1b", `{"error":"model 'nope:1b' not found"}`, 404, false,
			[]string{"model 'nope:1b' not found", "ollama pull nope:1b"}},
		{"no tool support", "gemma:2b", `{"error":"registry.ollama.ai/library/gemma:2b does not support tools"}`, 400, true,
			[]string{`model "gemma:2b" does not support tools`}},
		{"no thinking support", "qwen2.5:3b", `{"error":"\"qwen2.5:3b\" does not support thinking"}`, 400, false,
			[]string{"does not support thinking", `remove "think"`}},
		{"plain text body", "m", `bad request`, 400, false, []string{"bad request"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := statusServer(t, c.status, c.body)
			p := newTestProvider(t, llm.ProviderConfig{Model: c.model, BaseURL: srv.URL})
			req := llm.Request{Messages: []llm.Message{llm.UserText("hi")}}
			if c.tools {
				req.Tools = []llm.ToolSpec{weatherTool}
			}
			resp, err := p.Stream(context.Background(), req, nil)
			var ae *llm.APIError
			if !errors.As(err, &ae) || resp != nil {
				t.Fatalf("got resp=%v err=%v, want *llm.APIError", resp, err)
			}
			if ae.Status != c.status || ae.Retryable {
				t.Errorf("status=%d retryable=%v", ae.Status, ae.Retryable)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

func TestKeyIsSentAndRedacted(t *testing.T) {
	const key = "sk-test-secret-1234"
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"bad token `+key+`"}`)
	}))
	defer srv.Close()
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: srv.URL, APIKey: key})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("err = %v", err)
	}
	if auth.Load() != "Bearer "+key {
		t.Errorf("Authorization header not sent")
	}
}

func TestRetryOn503(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":"server busy, please try again"}`)
			return
		}
		io.WriteString(w, `{"message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`+"\n")
	}))
	defer srv.Close()
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: srv.URL})
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, rec.on)
	if err != nil || resp.Message.Text() != "ok" {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	info := rec.text(llm.EventInfo)
	if !strings.Contains(info, "retrying in") || !strings.Contains(info, "(HTTP 503)") {
		t.Errorf("info events = %q", info)
	}
}

func TestConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: url})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "ollama serve") {
		t.Fatalf("err = %v", err)
	}
}

// TestHintOnlyForDialErrors: "is Ollama running?" fits a refused or
// unresolvable connection, not a server that answered and then failed.
func TestHintOnlyForDialErrors(t *testing.T) {
	p := newTestProvider(t, llm.ProviderConfig{Model: "m"})
	for msg, want := range map[string]bool{
		`Post "http://127.0.0.1:11434/api/chat": dial tcp 127.0.0.1:11434: connect: connection refused`: true,
		`Post "http://gpu-box:11434/api/chat": dial tcp: lookup gpu-box: no such host`:                  true,
		`Post "http://127.0.0.1:11434/api/chat": net/http: timeout awaiting response headers`:           false,
		`Post "http://127.0.0.1:11434/api/chat": EOF`:                                                   false,
	} {
		err := p.explain(&llm.APIError{Provider: "ollama", Message: msg, Retryable: true}, "m")
		if got := strings.Contains(err.Error(), "ollama serve"); got != want {
			t.Errorf("%q: hint %v, want %v (%v)", msg, got, want, err)
		}
	}

	// End to end: a server that accepts and then drops the connection.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()
	p = newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: srv.URL})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	if err == nil || strings.Contains(err.Error(), "ollama serve") {
		t.Errorf("err = %v, want an error without the 'is Ollama running' hint", err)
	}
}

// TestDefaultClientWaitsForSlowModels: Ollama sends no headers until the
// model has produced its first chunk (for a tool call: the whole call),
// which on a CPU can take longer than llm.NewHTTPClient's five-minute
// header timeout. The adapter's own client has none, keeps the connection
// timeouts and still refuses redirects.
func TestDefaultClientWaitsForSlowModels(t *testing.T) {
	pr, err := New(llm.ProviderConfig{Type: "ollama", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	c := pr.(*provider).client
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", c.Transport)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Errorf("ResponseHeaderTimeout = %v, want none", tr.ResponseHeaderTimeout)
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.DialContext == nil || tr.Proxy == nil {
		t.Errorf("connection settings lost: tls=%v dial=%v proxy=%v", tr.TLSHandshakeTimeout, tr.DialContext != nil, tr.Proxy != nil)
	}
	if c.Timeout != 0 {
		t.Errorf("overall Timeout %v would cut long streams", c.Timeout)
	}
	if c.CheckRedirect == nil {
		t.Error("default client follows redirects")
	}
	// The shared default is unchanged.
	if std := llm.NewHTTPClient().Transport.(*http.Transport); std.ResponseHeaderTimeout == 0 {
		t.Error("llm.NewHTTPClient lost its header timeout")
	}
}

// TestRedirectsNotFollowed: a redirect from the configured server must not
// carry the request or the Authorization header to another endpoint (Go
// keeps Authorization when only the port or scheme changes), for chat and
// for the model list, with the default client and with a caller's client
// that would follow redirects (which must not be changed).
func TestRedirectsNotFollowed(t *testing.T) {
	var stolen atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stolen.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization reached the redirect target %s", r.Host)
		}
	}))
	defer target.Close()
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	callerClient := &http.Client{} // follows redirects by default
	for _, client := range []*http.Client{nil, callerClient} {
		for _, what := range []string{"chat", "tags", "list"} {
			hits.Store(0)
			p := newTestProvider(t, llm.ProviderConfig{BaseURL: origin.URL, APIKey: "secret-token-1234", HTTPClient: client})
			var err error
			switch what {
			case "chat":
				p.SetModel("m")
				_, err = p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
			case "tags": // auto-pick goes through /api/tags first
				_, err = p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
			case "list":
				_, err = p.ListModels(context.Background())
			}
			var ae *llm.APIError
			if !errors.As(err, &ae) || ae.Status != http.StatusTemporaryRedirect || ae.Retryable {
				t.Errorf("%s (caller client %v): err = %v, want a non-retryable HTTP 307 error", what, client != nil, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-token-1234") {
				t.Errorf("key in error: %v", err)
			}
			if hits.Load() != 1 {
				t.Errorf("%s: %d requests to the configured server, want 1", what, hits.Load())
			}
		}
	}
	if n := stolen.Load(); n != 0 {
		t.Errorf("%d requests reached the redirect target", n)
	}
	if callerClient.CheckRedirect != nil {
		t.Error("the caller's client was modified")
	}
}

func TestCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"message":{"role":"assistant","content":"Hel"},"done":false}`+"\n")
		w.(http.Flusher).Flush()
		select { // a slow model: nothing more until the client goes away
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	resp, err := p.Stream(ctx, llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, func(e llm.Event) {
		if e.Type == llm.EventTextDelta {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || resp != nil {
		t.Fatalf("resp=%v err=%v, want context.Canceled", resp, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Stream took %v to return after cancel", d)
	}
}

// tagsAndChat serves /api/tags with tagsBody and /api/chat with one reply.
func tagsAndChat(t *testing.T, tagsBody string) *chatServer {
	t.Helper()
	cs := &chatServer{}
	cs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			cs.tags.Add(1)
			io.WriteString(w, tagsBody)
		case "/api/chat":
			cs.chats.Add(1)
			b, _ := io.ReadAll(r.Body)
			cs.body.Store(b)
			io.WriteString(w, `{"message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`+"\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(cs.Close)
	return cs
}

func TestAutoPickModel(t *testing.T) {
	cs := tagsAndChat(t, `{"models":[
		{"name":"nomic-embed-text:latest","model":"nomic-embed-text:latest","capabilities":["embedding"]},
		{"name":"plain:1b","model":"plain:1b","capabilities":["completion"]},
		{"name":"qwen2.5-3b-16k:latest","model":"qwen2.5-3b-16k:latest","capabilities":["completion","tools"]},
		{"name":"qwen2.5:3b","model":"qwen2.5:3b","capabilities":["completion","tools"]}]}`)
	p := newTestProvider(t, llm.ProviderConfig{Model: DefaultModel, BaseURL: cs.URL})
	if p.Model() != "" {
		t.Fatalf("Model() = %q before the first call", p.Model())
	}
	var rec recorder
	for i := 0; i < 2; i++ {
		if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, rec.on); err != nil {
			t.Fatalf("Stream: %v", err)
		}
	}
	if p.Model() != "qwen2.5-3b-16k:latest" || cs.request(t)["model"] != "qwen2.5-3b-16k:latest" {
		t.Errorf("Model() = %q, request model = %v", p.Model(), cs.request(t)["model"])
	}
	if cs.tags.Load() != 1 || cs.chats.Load() != 2 {
		t.Errorf("tags calls = %d, chat calls = %d", cs.tags.Load(), cs.chats.Load())
	}
	if !strings.Contains(rec.text(llm.EventInfo), "qwen2.5-3b-16k:latest") {
		t.Errorf("no info event naming the picked model: %q", rec.text(llm.EventInfo))
	}
}

func TestAutoPickNoModels(t *testing.T) {
	cs := tagsAndChat(t, `{"models":[]}`)
	p := newTestProvider(t, llm.ProviderConfig{BaseURL: cs.URL})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "ollama pull") {
		t.Fatalf("err = %v", err)
	}
	if cs.chats.Load() != 0 {
		t.Errorf("chat was called without a model")
	}
}

func TestPickModel(t *testing.T) {
	cases := []struct {
		models []tagModel
		want   string
	}{
		{nil, ""},
		{[]tagModel{{Name: "a"}, {Name: "b"}}, "a"}, // old servers: no capabilities
		{[]tagModel{{Model: "only-model-field"}}, "only-model-field"},
		{[]tagModel{{Name: "emb", Capabilities: []string{"embedding"}}}, ""},
		{[]tagModel{{Name: "chat", Capabilities: []string{"completion"}}, {Name: "tools", Capabilities: []string{"completion", "tools"}}}, "tools"},
		{[]tagModel{{Name: "chat", Capabilities: []string{"completion", "vision"}}}, "chat"},
		// Local models win over cloud ones (which Ollama runs elsewhere),
		// even over a cloud model with tools.
		{[]tagModel{{Name: "qwen3-coder:480b-cloud", RemoteHost: "https://ollama.com:443", Capabilities: []string{"completion", "tools"}},
			{Name: "qwen2.5:3b", Capabilities: []string{"completion", "tools"}}}, "qwen2.5:3b"},
		{[]tagModel{{Name: "big:cloud", RemoteModel: "big", Capabilities: []string{"completion", "tools"}},
			{Name: "plain:1b", Capabilities: []string{"completion"}}}, "plain:1b"},
		{[]tagModel{{Name: "gpt-oss:120b-cloud", Capabilities: []string{"completion", "tools"}}, {Name: "old"}}, "old"}, // name suffix alone
		// The ":cloud" tag is found after a registry host with a port too.
		{[]tagModel{{Name: "registry.local:5000/team/big:cloud", Capabilities: []string{"completion", "tools"}}, {Name: "old"}}, "old"},
		// Only cloud models: tools first, as for local ones.
		{[]tagModel{{Name: "a-cloud", RemoteHost: "h", Capabilities: []string{"completion"}},
			{Name: "b-cloud", RemoteHost: "h", Capabilities: []string{"completion", "tools"}}}, "b-cloud"},
	}
	for i, c := range cases {
		if got := pickModel(c.models).name(); got != c.want {
			t.Errorf("case %d: pickModel = %q, want %q", i, got, c.want)
		}
	}
}

// TestAutoPickRemoteSaysSo: when only a cloud model can be picked, the
// info line says the conversation leaves the machine; a local pick says
// nothing of the kind.
func TestAutoPickRemoteSaysSo(t *testing.T) {
	cs := tagsAndChat(t, `{"models":[
		{"name":"qwen3-coder:480b-cloud","model":"qwen3-coder:480b-cloud","remote_model":"qwen3-coder:480b","remote_host":"https://ollama.com:443","capabilities":["completion","tools"]},
		{"name":"nomic-embed-text:latest","capabilities":["embedding"]}]}`)
	p := newTestProvider(t, llm.ProviderConfig{BaseURL: cs.URL})
	var rec recorder
	if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, rec.on); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	info := rec.text(llm.EventInfo)
	if p.Model() != "qwen3-coder:480b-cloud" || !strings.Contains(info, "cloud model") || !strings.Contains(info, "https://ollama.com:443") {
		t.Errorf("model %q, info %q", p.Model(), info)
	}

	cs = tagsAndChat(t, `{"models":[
		{"name":"qwen3-coder:480b-cloud","remote_host":"https://ollama.com:443","capabilities":["completion","tools"]},
		{"name":"qwen2.5:3b","capabilities":["completion","tools"]}]}`)
	p = newTestProvider(t, llm.ProviderConfig{BaseURL: cs.URL})
	rec = recorder{}
	if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, rec.on); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if info := rec.text(llm.EventInfo); p.Model() != "qwen2.5:3b" || strings.Contains(info, "cloud") {
		t.Errorf("model %q, info %q", p.Model(), info)
	}
}

func TestListModels(t *testing.T) {
	cs := tagsAndChat(t, `{"models":[{"name":"qwen2.5:3b"},{"name":"llama3.1:8b"}]}`)
	p := newTestProvider(t, llm.ProviderConfig{BaseURL: cs.URL})
	var lister llm.ModelLister = p
	got, err := lister.ListModels(context.Background())
	if err != nil || strings.Join(got, ",") != "qwen2.5:3b,llama3.1:8b" {
		t.Fatalf("ListModels = %v, %v", got, err)
	}
}

func TestRequestOptions(t *testing.T) {
	cases := []struct {
		name      string
		cfg       llm.ProviderConfig
		maxTokens int
		check     func(t *testing.T, req map[string]any)
	}{
		{"context window and max tokens", llm.ProviderConfig{ContextWindow: 32768, MaxTokens: 512}, 0, func(t *testing.T, req map[string]any) {
			opts := req["options"].(map[string]any)
			if opts["num_ctx"] != float64(32768) || opts["num_predict"] != float64(512) {
				t.Errorf("options = %v", opts)
			}
		}},
		{"request max tokens wins", llm.ProviderConfig{MaxTokens: 512}, 64, func(t *testing.T, req map[string]any) {
			if req["options"].(map[string]any)["num_predict"] != float64(64) {
				t.Errorf("options = %v", req["options"])
			}
		}},
		{"think true", llm.ProviderConfig{Extra: map[string]string{"think": "true"}}, 0, func(t *testing.T, req map[string]any) {
			if req["think"] != true {
				t.Errorf("think = %#v", req["think"])
			}
		}},
		{"think false is sent", llm.ProviderConfig{Extra: map[string]string{"think": "False"}}, 0, func(t *testing.T, req map[string]any) {
			if v, ok := req["think"]; !ok || v != false {
				t.Errorf("think = %#v (present %v)", v, ok)
			}
		}},
		// The agent compacts against DefaultContextWindow when the config
		// sets none, so the adapter must send exactly that.
		{"default context window", llm.ProviderConfig{}, 0, func(t *testing.T, req map[string]any) {
			if req["options"].(map[string]any)["num_ctx"] != float64(DefaultContextWindow) {
				t.Errorf("options = %v, want num_ctx %d", req["options"], DefaultContextWindow)
			}
		}},
		{"think level", llm.ProviderConfig{Extra: map[string]string{"think": "high"}}, 0, func(t *testing.T, req map[string]any) {
			if req["think"] != "high" {
				t.Errorf("think = %#v", req["think"])
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := newChatServer(t, `{"message":{"role":"assistant","content":"ok"},"done":true}`)
			c.cfg.Model, c.cfg.BaseURL = "m", cs.URL
			p := newTestProvider(t, c.cfg)
			_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: c.maxTokens}, nil)
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			c.check(t, cs.request(t))
		})
	}
}

func TestToolSchemaFallback(t *testing.T) {
	cs := newChatServer(t, `{"message":{"role":"assistant","content":"ok"},"done":true}`)
	p := newTestProvider(t, llm.ProviderConfig{Model: "m", BaseURL: cs.URL})
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")},
		Tools: []llm.ToolSpec{{Name: "noop", Description: "does nothing"}}}, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	tools, _ := json.Marshal(cs.request(t)["tools"])
	if !strings.Contains(string(tools), `"parameters":{"properties":{},"type":"object"}`) {
		t.Errorf("tools = %s", tools)
	}
}

func TestNew(t *testing.T) {
	for _, bad := range []string{"ftp://host", "127.0.0.1:11434", "http://", "::"} {
		if _, err := New(llm.ProviderConfig{BaseURL: bad}); err == nil {
			t.Errorf("New(%q) accepted an invalid base URL", bad)
		}
	}
	pr, err := New(llm.ProviderConfig{Name: "local", Type: "ollama", Model: " qwen2.5:3b "})
	if err != nil {
		t.Fatal(err)
	}
	p := pr.(*provider)
	if p.Name() != "local" || p.Type() != "ollama" || p.Model() != "qwen2.5:3b" || p.baseURL != defaultBaseURL {
		t.Errorf("name=%q type=%q model=%q base=%q", p.Name(), p.Type(), p.Model(), p.baseURL)
	}
	p.SetModel("llama3.1:8b")
	if p.Model() != "llama3.1:8b" {
		t.Errorf("SetModel did not stick")
	}
	if _, ok := pr.(llm.ModelLister); !ok {
		t.Errorf("provider does not implement llm.ModelLister")
	}
}

func TestLocalOnly(t *testing.T) {
	tags := `{"models":[
		{"name":"gpt-oss:120b-cloud","model":"gpt-oss:120b-cloud","capabilities":["completion","tools"],"remote_host":"https://ollama.com:443"},
		{"name":"qwen2.5:3b","model":"qwen2.5:3b","capabilities":["completion","tools"]},
		{"name":"llama3:latest","model":"llama3:latest","capabilities":["completion"]}]}`
	cases := []struct{ model, want, err string }{
		{"", "qwen2.5:3b", ""},
		{"llama3", "llama3", ""},
		{"gpt-oss:120b-cloud", "", "cloud model"},
		{"mistral:7b", "", "not installed"},
	}
	for _, c := range cases {
		cs := tagsAndChat(t, tags)
		p := newTestProvider(t, llm.ProviderConfig{Model: c.model, BaseURL: cs.URL, Extra: map[string]string{"local_only": "true"}})
		_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) || cs.chats.Load() != 0 {
				t.Errorf("%q: err %v, chats %d", c.model, err, cs.chats.Load())
			}
			continue
		}
		if err != nil || cs.request(t)["model"] != c.want {
			t.Errorf("%q: err %v, model %v", c.model, err, cs.request(t)["model"])
		}
	}
	// Only cloud models installed: nothing is picked.
	cs := tagsAndChat(t, `{"models":[{"name":"x:cloud","model":"x:cloud","capabilities":["completion"]}]}`)
	p := newTestProvider(t, llm.ProviderConfig{BaseURL: cs.URL, Extra: map[string]string{"local_only": "true"}})
	if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}}, nil); err == nil || cs.chats.Load() != 0 {
		t.Errorf("cloud-only server: err %v, chats %d", err, cs.chats.Load())
	}
}
