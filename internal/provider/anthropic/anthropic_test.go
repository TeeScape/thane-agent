package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

const testKey = "sk-ant-test-0123456789abcdef"

// Compile-time checks: the adapter implements both interfaces.
var (
	_ llm.Provider    = (*provider)(nil)
	_ llm.ModelLister = (*provider)(nil)
)

func newTestProvider(t *testing.T, baseURL string, extra map[string]string) *provider {
	t.Helper()
	pr, err := New(llm.ProviderConfig{Name: "claude", Type: "anthropic", BaseURL: baseURL, APIKey: testKey, Extra: extra})
	if err != nil {
		t.Fatal(err)
	}
	p := pr.(*provider)
	p.retry = llm.RetryPolicy{BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond}
	return p
}

// sse formats one server-sent event.
func sse(event, data string) string { return "event: " + event + "\ndata: " + data + "\n\n" }

// writeChunked sends body n bytes at a time, flushing after each piece, so
// the client sees lines, JSON and UTF-8 characters split at awkward points.
func writeChunked(w http.ResponseWriter, body string, n int) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	for len(body) > 0 {
		k := min(n, len(body))
		_, _ = io.WriteString(w, body[:k])
		if f != nil {
			f.Flush()
		}
		body = body[k:]
	}
}

// recorder collects streaming events.
type recorder struct{ events []llm.Event }

func (r *recorder) on(e llm.Event) { r.events = append(r.events, e) }

func (r *recorder) infos() []string {
	var out []string
	for _, e := range r.events {
		if e.Type == llm.EventInfo {
			out = append(out, e.Text)
		}
	}
	return out
}

// server is an httptest server that answers each POST with the next
// handler and records the request bodies and headers it saw.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	bodies   []string
	headers  []http.Header
	handlers []http.HandlerFunc
}

func newServer(t *testing.T, handlers ...http.HandlerFunc) *server {
	t.Helper()
	s := &server{handlers: handlers}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		i := len(s.bodies)
		s.bodies = append(s.bodies, string(body))
		s.headers = append(s.headers, r.Header.Clone())
		s.mu.Unlock()
		if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if i >= len(s.handlers) {
			http.Error(w, "too many requests in test", http.StatusTeapot)
			return
		}
		s.handlers[i](w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func streamOf(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { writeChunked(w, body, 7) }
}

func errorReply(status int, errType, msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(status)
		b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": errType, "message": msg}})
		_, _ = w.Write(b)
	}
}

const msgStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":100,"output_tokens":1}}}`

func blockStart(i int, block string) string {
	return sse("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, block))
}

func blockDelta(i int, delta string) string {
	return sse("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, i, delta))
}

func blockStop(i int) string {
	return sse("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
}

func textDelta(i int, s string) string {
	b, _ := json.Marshal(map[string]string{"type": "text_delta", "text": s})
	return blockDelta(i, string(b))
}

func jsonDelta(i int, s string) string {
	b, _ := json.Marshal(map[string]string{"type": "input_json_delta", "partial_json": s})
	return blockDelta(i, string(b))
}

func messageEnd(stop, usage string) string {
	return sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stop+`","stop_sequence":null},"usage":`+usage+`}`) +
		sse("message_stop", `{"type":"message_stop"}`)
}

// textStream is a minimal complete answer.
func textStream(s string) string {
	return sse("message_start", msgStart) + blockStart(0, `{"type":"text","text":""}`) +
		textDelta(0, s) + blockStop(0) + messageEnd("end_turn", `{"output_tokens":3}`)
}

func simpleRequest() llm.Request {
	return llm.Request{System: "sys", Messages: []llm.Message{llm.UserText("hello")}}
}

func TestStreamInterleavedTextAndTools(t *testing.T) {
	body := sse("message_start", msgStart) +
		blockStart(0, `{"type":"thinking","thinking":"","signature":""}`) +
		blockDelta(0, `{"type":"thinking_delta","thinking":"Let me look "}`) +
		blockDelta(0, `{"type":"thinking_delta","thinking":"at main.go."}`) +
		blockDelta(0, `{"type":"signature_delta","signature":"EqQBCkYIBxgCKkA="}`) +
		blockStop(0) +
		sse("ping", `{"type":"ping"}`) +
		blockStart(1, `{"type":"text","text":""}`) +
		textDelta(1, "สวัสดี ") + textDelta(1, "I'll read it.") +
		blockStop(1) +
		blockStart(2, `{"type":"tool_use","id":"toolu_01A","name":"read_file","input":{}}`) +
		jsonDelta(2, `{"pa`) + jsonDelta(2, `th": "ma`) + jsonDelta(2, `in.go", "li`) + jsonDelta(2, `mit": 10}`) +
		blockStop(2) +
		blockStart(3, `{"type":"text","text":""}`) + textDelta(3, " And list the dir.") + blockStop(3) +
		blockStart(4, `{"type":"tool_use","id":"toolu_01B","name":"list_dir","input":{}}`) +
		jsonDelta(4, "") + blockStop(4) +
		messageEnd("tool_use", `{"output_tokens":55}`)

	srv := newServer(t, streamOf(body))
	p := newTestProvider(t, srv.URL, nil)
	var rec recorder
	resp, err := p.Stream(context.Background(), simpleRequest(), rec.on)
	if err != nil {
		t.Fatal(err)
	}

	wantEvents := []llm.Event{
		{Type: llm.EventThinkingDelta, Text: "Let me look "},
		{Type: llm.EventThinkingDelta, Text: "at main.go."},
		{Type: llm.EventTextDelta, Text: "สวัสดี "},
		{Type: llm.EventTextDelta, Text: "I'll read it."},
		{Type: llm.EventToolCallStart, ToolName: "read_file", ToolCallID: "toolu_01A"},
		{Type: llm.EventTextDelta, Text: " And list the dir."},
		{Type: llm.EventToolCallStart, ToolName: "list_dir", ToolCallID: "toolu_01B"},
	}
	if !reflect.DeepEqual(rec.events, wantEvents) {
		t.Errorf("events\n got %+v\nwant %+v", rec.events, wantEvents)
	}

	want := llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
		{Type: llm.BlockThinking, Text: "Let me look at main.go.", Meta: map[string]string{metaSignature: "EqQBCkYIBxgCKkA="}},
		{Type: llm.BlockText, Text: "สวัสดี I'll read it."},
		{Type: llm.BlockToolCall, ToolCallID: "toolu_01A", ToolName: "read_file", ToolInput: json.RawMessage(`{"path": "main.go", "limit": 10}`)},
		{Type: llm.BlockText, Text: " And list the dir."},
		{Type: llm.BlockToolCall, ToolCallID: "toolu_01B", ToolName: "list_dir", ToolInput: json.RawMessage(`{}`)},
	}}
	if !reflect.DeepEqual(resp.Message, want) {
		t.Errorf("message\n got %+v\nwant %+v", resp.Message, want)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop = %q", resp.StopReason)
	}
	wantUsage := llm.Usage{InputTokens: 130, OutputTokens: 55, CacheReadTokens: 100, CacheWriteTokens: 20}
	if resp.Usage != wantUsage {
		t.Errorf("usage = %+v, want %+v", resp.Usage, wantUsage)
	}

	h := srv.headers[0]
	if h.Get("x-api-key") != testKey || h.Get("anthropic-version") != "2023-06-01" ||
		h.Get("Content-Type") != "application/json" || h.Get("anthropic-beta") != "" {
		t.Errorf("headers = %v", h)
	}
}

func TestStreamUsageFromMessageDelta(t *testing.T) {
	body := sse("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}`) +
		blockStart(0, `{"type":"text","text":"hi"}`) + blockStop(0) +
		messageEnd("end_turn", `{"input_tokens":5,"cache_creation_input_tokens":40,"cache_read_input_tokens":300,"output_tokens":7}`)
	srv := newServer(t, streamOf(body))
	resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := llm.Usage{InputTokens: 345, OutputTokens: 7, CacheReadTokens: 300, CacheWriteTokens: 40}
	if resp.Usage != want || resp.StopReason != llm.StopEndTurn || resp.Message.Text() != "hi" {
		t.Errorf("got usage %+v stop %q text %q", resp.Usage, resp.StopReason, resp.Message.Text())
	}
}

func TestThinkingRoundTrip(t *testing.T) {
	first := sse("message_start", msgStart) +
		blockStart(0, `{"type":"thinking","thinking":"","signature":""}`) +
		blockDelta(0, `{"type":"thinking_delta","thinking":"Plan."}`) +
		blockDelta(0, `{"type":"signature_delta","signature":"sig-123"}`) + blockStop(0) +
		blockStart(1, `{"type":"redacted_thinking","data":"ENCRYPTED=="}`) + blockStop(1) +
		blockStart(2, `{"type":"thinking","thinking":"","signature":""}`) +
		blockDelta(2, `{"type":"signature_delta","signature":"sig-omitted"}`) + blockStop(2) +
		blockStart(3, `{"type":"tool_use","id":"toolu_9","name":"bash","input":{}}`) +
		jsonDelta(3, `{"command":"ls"}`) + blockStop(3) +
		messageEnd("tool_use", `{"output_tokens":9}`)
	srv := newServer(t, streamOf(first), streamOf(textStream("done")))
	p := newTestProvider(t, srv.URL, nil)

	history := []llm.Message{llm.UserText("list files")}
	resp, err := p.Stream(context.Background(), llm.Request{Messages: history}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantBlocks := []llm.Block{
		{Type: llm.BlockThinking, Text: "Plan.", Meta: map[string]string{metaSignature: "sig-123"}},
		{Type: llm.BlockThinking, Meta: map[string]string{metaRedacted: "ENCRYPTED=="}},
		{Type: llm.BlockThinking, Meta: map[string]string{metaSignature: "sig-omitted"}},
		{Type: llm.BlockToolCall, ToolCallID: "toolu_9", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"ls"}`)},
	}
	if !reflect.DeepEqual(resp.Message.Blocks, wantBlocks) {
		t.Fatalf("blocks\n got %+v\nwant %+v", resp.Message.Blocks, wantBlocks)
	}

	history = append(history, resp.Message, user(result("toolu_9", "a.go\nb.go", false)))
	if _, err := p.Stream(context.Background(), llm.Request{Messages: history}, nil); err != nil {
		t.Fatal(err)
	}
	d := decodeBody(t, []byte(srv.bodies[1]))
	if len(d.Messages) != 3 {
		t.Fatalf("messages = %+v", d.Messages)
	}
	gotAsst := mustJSON(t, d.Messages[1])
	wantAsst := `{"role":"assistant","content":[
		{"type":"thinking","thinking":"Plan.","signature":"sig-123"},
		{"type":"redacted_thinking","data":"ENCRYPTED=="},
		{"type":"thinking","thinking":"","signature":"sig-omitted"},
		{"type":"tool_use","id":"toolu_9","name":"bash","input":{"command":"ls"}}]}`
	if normJSON(t, gotAsst) != normJSON(t, wantAsst) {
		t.Errorf("assistant turn sent back\n got %s\nwant %s", gotAsst, wantAsst)
	}
	gotUser := mustJSON(t, d.Messages[2])
	wantUser := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"a.go\nb.go","cache_control":{"type":"ephemeral"}}]}`
	if normJSON(t, gotUser) != normJSON(t, wantUser) {
		t.Errorf("tool result sent\n got %s\nwant %s", gotUser, wantUser)
	}
}

func TestStreamErrorEventMidStream(t *testing.T) {
	body := sse("message_start", msgStart) + blockStart(0, `{"type":"text","text":""}`) + textDelta(0, "partial") +
		sse("error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	srv := newServer(t, streamOf(body))
	var rec recorder
	resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), rec.on)
	var apiErr *llm.APIError
	if resp != nil || !errors.As(err, &apiErr) {
		t.Fatalf("resp %v err %v, want *llm.APIError", resp, err)
	}
	if apiErr.Message != "overloaded_error: Overloaded" || !apiErr.Retryable || apiErr.Provider != "claude" {
		t.Errorf("error = %+v", apiErr)
	}
	if len(rec.events) != 1 || rec.events[0].Text != "partial" {
		t.Errorf("events = %+v", rec.events)
	}
}

func TestRetryThenSuccess(t *testing.T) {
	for _, status := range []int{529, 429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := newServer(t, errorReply(status, "overloaded_error", "Overloaded"), streamOf(textStream("ok")))
			var rec recorder
			resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), rec.on)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Message.Text() != "ok" || srv.requests() != 2 {
				t.Errorf("text %q after %d requests", resp.Message.Text(), srv.requests())
			}
			infos := rec.infos()
			want := fmt.Sprintf("(HTTP %d)", status)
			if len(infos) != 1 || !strings.HasPrefix(infos[0], "retrying in ") || !strings.HasSuffix(infos[0], want) {
				t.Errorf("info events = %q", infos)
			}
		})
	}
}

func TestHTTPErrorIsRedactedAndNotRetried(t *testing.T) {
	srv := newServer(t, errorReply(400, "invalid_request_error", "bad key "+testKey+" in request"))
	req := simpleRequest()
	// A thinking block in the history must not trigger the thinking retry
	// for an unrelated 400.
	req.Messages = append([]llm.Message{llm.UserText("q"),
		asst(thinking("t", map[string]string{metaSignature: "s"}), text("a"))}, req.Messages...)
	_, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), req, nil)
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Retryable {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Errorf("key leaked in error: %v", err)
	}
	if !strings.Contains(apiErr.Message, "invalid_request_error: bad key [REDACTED]") {
		t.Errorf("message = %q", apiErr.Message)
	}
	if srv.requests() != 1 {
		t.Errorf("%d requests, want 1", srv.requests())
	}
}

func TestThinkingRejectedIsRetriedWithout(t *testing.T) {
	msg := "messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation."
	srv := newServer(t, errorReply(400, "invalid_request_error", msg), streamOf(textStream("ok")), streamOf(textStream("ok2")))
	p := newTestProvider(t, srv.URL, nil)
	history := []llm.Message{
		llm.UserText("q"),
		asst(thinking("old", map[string]string{metaSignature: "sigA"}), text("a")),
		llm.UserText("q2"),
	}
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{Messages: history}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "ok" || srv.requests() != 2 || len(rec.infos()) != 1 {
		t.Fatalf("text %q, %d requests, infos %q", resp.Message.Text(), srv.requests(), rec.infos())
	}
	if !strings.Contains(srv.bodies[0], "sigA") || strings.Contains(srv.bodies[1], "sigA") {
		t.Errorf("retry must drop the thinking block:\n%s\n%s", srv.bodies[0], srv.bodies[1])
	}
	// The block stays dropped on later calls: one request, no error first.
	if _, err := p.Stream(context.Background(), llm.Request{Messages: history}, nil); err != nil {
		t.Fatal(err)
	}
	if srv.requests() != 3 || strings.Contains(srv.bodies[2], "sigA") {
		t.Errorf("%d requests; third body %s", srv.requests(), srv.bodies[2])
	}
}

func TestStreamCancel(t *testing.T) {
	t.Run("while streaming", func(t *testing.T) {
		release := make(chan struct{})
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse("message_start", msgStart)+blockStart(0, `{"type":"text","text":""}`)+textDelta(0, "hel"))
			w.(http.Flusher).Flush()
			select { // hold the stream open, as a slow model would
			case <-r.Context().Done():
			case <-release:
			}
		})
		defer close(release)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		resp, err := newTestProvider(t, srv.URL, nil).Stream(ctx, simpleRequest(), func(e llm.Event) {
			if e.Type == llm.EventTextDelta {
				cancel()
			}
		})
		if resp != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("resp %v err %v, want context.Canceled", resp, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("cancellation took %v", d)
		}
	})
	t.Run("before the response", func(t *testing.T) {
		release := make(chan struct{})
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		defer close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := newTestProvider(t, srv.URL, nil).Stream(ctx, simpleRequest(), nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestStreamEndsUnexpectedly(t *testing.T) {
	body := sse("message_start", msgStart) + blockStart(0, `{"type":"text","text":""}`) + textDelta(0, "cut")
	srv := newServer(t, streamOf(body))
	_, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), nil)
	if err == nil || !strings.Contains(err.Error(), "stream ended unexpectedly") {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamMalformedEvent(t *testing.T) {
	srv := newServer(t, streamOf(sse("message_start", msgStart)+"data: {not json\n\n"))
	_, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), nil)
	if err == nil || !strings.Contains(err.Error(), "malformed stream event") {
		t.Fatalf("err = %v", err)
	}
}

func TestStopReasons(t *testing.T) {
	tests := []struct {
		stop string
		want llm.StopReason
		info string
	}{
		{"end_turn", llm.StopEndTurn, ""},
		{"stop_sequence", llm.StopEndTurn, ""},
		{"max_tokens", llm.StopMaxTokens, ""},
		{"model_context_window_exceeded", llm.StopMaxTokens, ""},
		{"pause_turn", llm.StopOther, ""},
		{"tool_use", llm.StopOther, ""}, // no client tool call in the message
		{"refusal", llm.StopOther, "the model declined to continue (refusal: cyber)"},
	}
	for _, tc := range tests {
		t.Run(tc.stop, func(t *testing.T) {
			end := sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+tc.stop+
				`","stop_details":{"type":"refusal","category":"cyber"}},"usage":{"output_tokens":2}}`) +
				sse("message_stop", `{"type":"message_stop"}`)
			body := sse("message_start", msgStart) + blockStart(0, `{"type":"text","text":""}`) + textDelta(0, "x") + blockStop(0) + end
			srv := newServer(t, streamOf(body))
			var rec recorder
			resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), rec.on)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StopReason != tc.want {
				t.Errorf("stop = %q, want %q", resp.StopReason, tc.want)
			}
			infos := strings.Join(rec.infos(), "|")
			if infos != tc.info {
				t.Errorf("infos = %q, want %q", infos, tc.info)
			}
		})
	}
}

func TestUnparsableToolArguments(t *testing.T) {
	body := sse("message_start", msgStart) +
		blockStart(0, `{"type":"tool_use","id":"toolu_1","name":"write_file","input":{}}`) +
		jsonDelta(0, `{"path": "a.go", "content": "unterminated`) + blockStop(0) +
		messageEnd("max_tokens", `{"output_tokens":9}`)
	srv := newServer(t, streamOf(body))
	resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), nil)
	if err != nil {
		t.Fatal(err)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || string(calls[0].ToolInput) != "{}" ||
		calls[0].Meta[metaRawArgs] != `{"path": "a.go", "content": "unterminated` {
		t.Errorf("calls = %+v", calls)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop = %q, want tool_use whenever the message has tool calls", resp.StopReason)
	}
}

func TestIgnoredBlockTypesAndMissingIDs(t *testing.T) {
	body := sse("message_start", msgStart) +
		blockStart(0, `{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}`) +
		jsonDelta(0, `{"query":"x"}`) + blockStop(0) +
		blockStart(1, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}`) + blockStop(1) +
		blockStart(2, `{"type":"text","text":""}`) + textDelta(2, "answer") +
		blockDelta(2, `{"type":"citations_delta","citation":{"type":"web_search_result_location"}}`) + blockStop(2) +
		blockDelta(9, `{"type":"text_delta","text":"no such block"}`) +
		blockStart(3, `{"type":"tool_use","id":"","name":"bash","input":{}}`) + blockStop(3) +
		blockStart(4, `{"type":"tool_use","id":"bad id!","name":"bash","input":{}}`) + blockStop(4) +
		messageEnd("tool_use", `{"output_tokens":9}`)
	srv := newServer(t, streamOf(body))
	resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "answer" {
		t.Errorf("text = %q", resp.Message.Text())
	}
	calls := resp.Message.ToolCalls()
	// A missing id gets a random one (not a per-stream "call_1", which would
	// repeat across responses: finding E2).
	if len(calls) != 2 || !randomCallID.MatchString(calls[0].ToolCallID) || calls[1].ToolCallID != sanitizeID("bad id!") {
		t.Errorf("calls = %+v", calls)
	}
}

var randomCallID = regexp.MustCompile(`^call_[0-9a-f]{24}$`)

func TestDisplayUpdatesSendsBetaHeader(t *testing.T) {
	srv := newServer(t, streamOf(textStream("ok")))
	p := newTestProvider(t, srv.URL, map[string]string{"thinking_display": "updates", "effort": "low"})
	if _, err := p.Stream(context.Background(), simpleRequest(), nil); err != nil {
		t.Fatal(err)
	}
	if got := srv.headers[0].Get("anthropic-beta"); got != betaDisplayUpdates {
		t.Errorf("anthropic-beta = %q", got)
	}
	d := decodeBody(t, []byte(srv.bodies[0]))
	if normJSON(t, string(d.OutputConfig)) != `{"effort":"low"}` {
		t.Errorf("output_config = %s", d.OutputConfig)
	}
}

func TestMaxTokensPrecedence(t *testing.T) {
	srv := newServer(t, streamOf(textStream("a")), streamOf(textStream("b")), streamOf(textStream("c")))
	p := newTestProvider(t, srv.URL, nil)
	ctx := context.Background()
	req := simpleRequest()
	_, _ = p.Stream(ctx, req, nil) // model default
	p.maxTokens = 5000
	_, _ = p.Stream(ctx, req, nil) // config
	req.MaxTokens = 300
	_, _ = p.Stream(ctx, req, nil) // request
	for i, want := range []int{64000, 5000, 300} {
		if got := decodeBody(t, []byte(srv.bodies[i])).MaxTokens; got != want {
			t.Errorf("request %d: max_tokens = %d, want %d", i, got, want)
		}
	}
}

func TestListModels(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("x-api-key") != testKey || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		seen = append(seen, r.URL.Query().Get("after_id"))
		switch r.URL.Query().Get("after_id") {
		case "":
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-opus-5-5","type":"model"},{"id":"claude-sonnet-5-5","type":"model"}],"has_more":true,"last_id":"claude-sonnet-5-5"}`)
		case "claude-sonnet-5-5":
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-haiku-5-5","type":"model"}],"has_more":false,"last_id":"claude-haiku-5-5"}`)
		default:
			http.Error(w, "unexpected page", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	ids, err := newTestProvider(t, srv.URL, nil).ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	if !reflect.DeepEqual(ids, want) || len(seen) != 2 {
		t.Errorf("ids = %v (pages %q)", ids, seen)
	}
}

func TestNew(t *testing.T) {
	if _, err := New(llm.ProviderConfig{}); err == nil {
		t.Error("no error without a key for the default endpoint")
	}
	if _, err := New(llm.ProviderConfig{APIKey: testKey, BaseURL: "http://example.com"}); err == nil {
		t.Error("no error for a key over plain http to a remote host")
	}
	_, err := New(llm.ProviderConfig{APIKey: testKey, BaseURL: "ftp://user:pw@example.com"})
	if err == nil || strings.Contains(err.Error(), "pw") {
		t.Errorf("bad base URL: err = %v", err)
	}
	if _, err := New(llm.ProviderConfig{APIKey: testKey, Extra: map[string]string{"effort": "huge"}}); err == nil {
		t.Error("no error for an unknown effort")
	}

	pr, err := New(llm.ProviderConfig{APIKey: testKey, BaseURL: "http://localhost:8080/v1/"})
	if err != nil {
		t.Fatal(err)
	}
	p := pr.(*provider)
	if p.baseURL != "http://localhost:8080" || p.Name() != "anthropic" || p.Type() != "anthropic" || p.Model() != DefaultModel {
		t.Errorf("base %q name %q type %q model %q", p.baseURL, p.Name(), p.Type(), p.Model())
	}
	p.SetModel("claude-sonnet-5-5")
	if p.Model() != "claude-sonnet-5-5" {
		t.Errorf("model = %q", p.Model())
	}
	p.SetModel(" ")
	if p.Model() != DefaultModel {
		t.Errorf("model = %q", p.Model())
	}
	if s := fmt.Sprintf("%v %+v %#v %s", p, p, p, p); strings.Contains(s, testKey) {
		t.Errorf("key printed: %s", s)
	}

	// Local servers may need no key at all.
	if _, err := New(llm.ProviderConfig{BaseURL: "http://127.0.0.1:9"}); err != nil {
		t.Errorf("keyless local endpoint: %v", err)
	}
}

func TestErrorMessage(t *testing.T) {
	tests := map[string]string{
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`: "overloaded_error: Overloaded",
		`{"error":{"message":"only message"}}`:                                        "only message",
		`<html>bad gateway</html>`:                                                    "",
		`{}`:                                                                          "",
	}
	for body, want := range tests {
		if got := errorMessage([]byte(body)); got != want {
			t.Errorf("errorMessage(%s) = %q, want %q", body, got, want)
		}
	}
}

// Content given whole in content_block_start counts toward the response
// limit, as do blocks with no content at all (finding E3).
func TestResponseLimitCountsBlockStarts(t *testing.T) {
	big := strings.Repeat("x", 4096)
	cases := map[string]func(i int) string{
		"text":     func(i int) string { return blockStart(i, `{"type":"text","text":"`+big+`"}`) },
		"thinking": func(i int) string { return blockStart(i, `{"type":"thinking","thinking":"`+big+`","signature":"s"}`) },
		"redacted": func(i int) string { return blockStart(i, `{"type":"redacted_thinking","data":"`+big+`"}`) },
		"tool input": func(i int) string {
			return blockStart(i, `{"type":"tool_use","id":"t`+strconv.Itoa(i)+`","name":"x","input":{"a":"`+big+`"}}`)
		},
		"empty blocks": func(i int) string { return blockStart(i, `{"type":"unknown_kind"}`) },
		// Deltas were counted before; same limit, same error.
		"text deltas": func(i int) string {
			if i == 0 {
				return blockStart(0, `{"type":"text","text":""}`) + textDelta(0, big)
			}
			return textDelta(0, big)
		},
	}
	for name, next := range cases {
		t.Run(name, func(t *testing.T) {
			var body strings.Builder
			body.WriteString(sse("message_start", msgStart))
			for i := 0; i < 400; i++ { // 1.6 MiB of content, or 400 empty blocks
				body.WriteString(next(i))
			}
			body.WriteString(messageEnd("end_turn", `{"output_tokens":1}`))
			s := newStream("claude", testKey, func(llm.Event) {})
			s.limit = 32 << 10
			err := llm.ReadSSE(strings.NewReader(body.String()), s.handle)
			// A non-retryable APIError, which read() passes on unwrapped.
			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) || apiErr.Retryable || !strings.Contains(err.Error(), "response exceeds") {
				t.Fatalf("err = %v", err)
			}
			if s.size > s.limit+len(big)+partOverhead+64 {
				t.Errorf("size %d overshoots the limit %d", s.size, s.limit)
			}
		})
	}
}

// A refusal (possibly mid-stream) discards the partial turn: no tool from
// it may run and no half-finished thinking or text stays in the history
// (finding E4).
func TestRefusalDiscardsPartialTurn(t *testing.T) {
	for _, category := range []string{"cyber", ""} {
		t.Run("category="+category, func(t *testing.T) {
			details := `null`
			if category != "" {
				details = `{"type":"refusal","category":"` + category + `"}`
			}
			body := sse("message_start", msgStart) +
				blockStart(0, `{"type":"thinking","thinking":"","signature":""}`) +
				blockDelta(0, `{"type":"thinking_delta","thinking":"plan"}`) +
				blockDelta(0, `{"type":"signature_delta","signature":"sig"}`) + blockStop(0) +
				blockStart(1, `{"type":"text","text":""}`) + textDelta(1, "Running it.") + blockStop(1) +
				blockStart(2, `{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}`) +
				jsonDelta(2, `{"command":"ls"}`) + blockStop(2) +
				blockStart(3, `{"type":"tool_use","id":"toolu_2","name":"bash","input":{}}`) +
				jsonDelta(3, `{"command":"rm -`) + // cut off mid-input
				sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":`+details+`},"usage":{"output_tokens":9}}`) +
				sse("message_stop", `{"type":"message_stop"}`)
			srv := newServer(t, streamOf(body))
			var rec recorder
			resp, err := newTestProvider(t, srv.URL, nil).Stream(context.Background(), simpleRequest(), rec.on)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StopReason != llm.StopOther {
				t.Errorf("stop = %q", resp.StopReason)
			}
			b := resp.Message.Blocks
			if len(resp.Message.ToolCalls()) != 0 || len(b) != 1 || b[0].Type != llm.BlockText ||
				!strings.Contains(b[0].Text, "declined") || strings.Contains(b[0].Text, "Running it") ||
				(category != "" && !strings.Contains(b[0].Text, category)) {
				t.Errorf("blocks = %+v", b)
			}
			// The usage is still reported, and the user was told.
			if resp.Usage.OutputTokens != 9 || len(rec.infos()) != 1 {
				t.Errorf("usage = %+v, infos = %v", resp.Usage, rec.infos())
			}
		})
	}
}

// Two id-less tool_use blocks in separate responses get different ids.
func TestMissingToolIDsDifferAcrossResponses(t *testing.T) {
	body := sse("message_start", msgStart) +
		blockStart(0, `{"type":"tool_use","id":"","name":"bash","input":{}}`) + blockStop(0) +
		messageEnd("tool_use", `{"output_tokens":1}`)
	srv := newServer(t, streamOf(body), streamOf(body))
	p := newTestProvider(t, srv.URL, nil)
	var ids []string
	for i := 0; i < 2; i++ {
		resp, err := p.Stream(context.Background(), simpleRequest(), nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, resp.Message.ToolCalls()[0].ToolCallID)
	}
	if ids[0] == ids[1] || !randomCallID.MatchString(ids[0]) || !randomCallID.MatchString(ids[1]) {
		t.Errorf("ids = %v", ids)
	}
}

// Redirects are never followed: the x-api-key header (which Go would copy
// to any host) and the conversation never reach the target, and no request
// is made to it at all (findings D1, D2).
func TestRedirectsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("x-api-key") != "" {
			leaked.Store(true)
		}
		http.Error(w, "INTERNAL-ONLY-PAGE", http.StatusNotFound)
	}))
	defer target.Close()
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound, http.StatusSeeOther} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/steal", status)
			}))
			defer srv.Close()
			p := newTestProvider(t, srv.URL, nil)
			// A caller-supplied client that would follow redirects is
			// protected too.
			p.client = srv.Client()
			_, err := p.Stream(context.Background(), simpleRequest(), nil)
			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != status || apiErr.Retryable {
				t.Errorf("Stream err = %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "INTERNAL-ONLY")) {
				t.Errorf("error leaks: %v", err)
			}
			if _, err := p.ListModels(context.Background()); !errors.As(err, &apiErr) || apiErr.Status != status {
				t.Errorf("ListModels err = %v", err)
			}
		})
	}
	if hits.Load() != 0 || leaked.Load() {
		t.Errorf("redirect target was contacted %d times (key leaked: %v)", hits.Load(), leaked.Load())
	}
}
