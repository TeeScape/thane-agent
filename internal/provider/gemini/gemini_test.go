package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

const testKey = "test-key-123456"

func newTestProvider(t *testing.T, base string, extra map[string]string) *Provider {
	t.Helper()
	p, err := New(llm.ProviderConfig{Name: "gem", Type: "gemini", Model: "gemini-test", BaseURL: base, APIKey: testKey, Extra: extra})
	if err != nil {
		t.Fatal(err)
	}
	return p.(*Provider)
}

// writeSSE writes body in small pieces, flushing after each, so that lines
// and JSON objects arrive split at awkward points.
func writeSSE(w http.ResponseWriter, body string, piece int) {
	w.Header().Set("Content-Type", "text/event-stream")
	f, _ := w.(http.Flusher)
	for len(body) > 0 {
		n := min(piece, len(body))
		io.WriteString(w, body[:n])
		body = body[n:]
		if f != nil {
			f.Flush()
		}
	}
}

// sse formats chunks as SSE events.
func sse(chunks ...string) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString("data: " + c + "\r\n\r\n")
	}
	return b.String()
}

// streamServer serves body for every streamGenerateContent call, after
// checking the request, and records the last request body.
func streamServer(t *testing.T, body string, lastBody *[]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/models/gemini-test:streamGenerateContent" ||
			r.URL.Query().Get("alt") != "sse" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if strings.Contains(r.URL.String(), testKey) {
			t.Error("API key in URL")
		}
		if r.Header.Get("x-goog-api-key") != testKey {
			t.Error("missing x-goog-api-key header")
		}
		b, _ := io.ReadAll(r.Body)
		if lastBody != nil {
			*lastBody = b
		}
		writeSSE(w, body, 7)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type recorder struct{ events []llm.Event }

func (r *recorder) on(e llm.Event) { r.events = append(r.events, e) }

func (r *recorder) text(typ llm.EventType) string {
	var s string
	for _, e := range r.events {
		if e.Type == typ {
			s += e.Text
		}
	}
	return s
}

func TestStreamTextThoughtsAndSignature(t *testing.T) {
	body := sse(
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"**Plan**\n\nI will ","thought":true}]},"index":0}],"usageMetadata":{"promptTokenCount":18,"thoughtsTokenCount":124}}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"multiply.","thought":true}]},"index":0}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"17 times 23 "},{"text":"is 391."}]},"index":0}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"SIG=="}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":18,"candidatesTokenCount":12,"thoughtsTokenCount":235,"cachedContentTokenCount":4}}`,
	)
	var sent []byte
	srv := streamServer(t, body, &sent)
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{System: "Be brief.", Messages: []llm.Message{llm.UserText("17*23?")}}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, resp.Message, `{"role":"assistant","blocks":[
		{"type":"thinking","text":"**Plan**\n\nI will multiply."},
		{"type":"text","text":"17 times 23 is 391.","meta":{"gemini.thought_signature":"SIG=="}}]}`)
	if resp.StopReason != llm.StopEndTurn {
		t.Errorf("stop = %s", resp.StopReason)
	}
	want := llm.Usage{InputTokens: 18, OutputTokens: 12 + 235, CacheReadTokens: 4}
	if resp.Usage != want {
		t.Errorf("usage = %+v, want %+v", resp.Usage, want)
	}
	if got := rec.text(llm.EventThinkingDelta); got != "**Plan**\n\nI will multiply." {
		t.Errorf("thinking events %q", got)
	}
	if got := rec.text(llm.EventTextDelta); got != "17 times 23 is 391." {
		t.Errorf("text events %q", got)
	}
	jsonEqual(t, json.RawMessage(sent), `{
		"systemInstruction":{"parts":[{"text":"Be brief."}]},
		"contents":[{"role":"user","parts":[{"text":"17*23?"}]}],
		"generationConfig":{"thinkingConfig":{"includeThoughts":true}}}`)
}

func TestStreamParallelCalls(t *testing.T) {
	body := sse(
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"Checking both."}]}}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Paris"},"id":"call_9"},"thoughtSignature":"S1"}]}}]}`,
		// Second call without an id (older models): one is generated.
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{ "city" : "London" }}}]}}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"noargs","id":"weird.id/1"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":78,"candidatesTokenCount":62}}`,
	)
	srv := streamServer(t, body, nil)
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("weather")}}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	// The id-less call gets a random id (see TestGeneratedCallIDsUnique).
	gen := resp.Message.Blocks[2].ToolCallID
	if !generatedID.MatchString(gen) {
		t.Fatalf("generated id %q", gen)
	}
	withGen := func(s string) string { return strings.ReplaceAll(s, "GEN", gen) }
	jsonEqual(t, resp.Message, withGen(`{"role":"assistant","blocks":[
		{"type":"text","text":"Checking both."},
		{"type":"tool_call","tool_call_id":"call_9","tool_name":"get_weather","tool_input":{"city":"Paris"},"meta":{"gemini.thought_signature":"S1"}},
		{"type":"tool_call","tool_call_id":"GEN","tool_name":"get_weather","tool_input":{"city":"London"}},
		{"type":"tool_call","tool_call_id":"weird_id_1","tool_name":"noargs","tool_input":{}}]}`))
	if string(resp.Message.Blocks[2].ToolInput) != `{"city":"London"}` {
		t.Errorf("arguments not compacted: %s", resp.Message.Blocks[2].ToolInput)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("stop = %s, want tool_use", resp.StopReason)
	}
	var starts []string
	for _, e := range rec.events {
		if e.Type == llm.EventToolCallStart {
			starts = append(starts, e.ToolName+"/"+e.ToolCallID)
		}
	}
	if strings.Join(starts, ",") != withGen("get_weather/call_9,get_weather/GEN,noargs/weird_id_1") {
		t.Errorf("tool call events %v", starts)
	}

	// The response goes back into the history unchanged: the first call
	// keeps its real signature, the others get none.
	results := llm.Message{Role: llm.RoleUser}
	for _, c := range resp.Message.ToolCalls() {
		results.Blocks = append(results.Blocks, llm.Block{Type: llm.BlockToolResult, ToolCallID: c.ToolCallID, ToolName: c.ToolName, ToolOutput: "ok"})
	}
	jsonEqual(t, convertMessages([]llm.Message{resp.Message, results}), withGen(`[
		{"role":"model","parts":[
			{"text":"Checking both."},
			{"functionCall":{"id":"call_9","name":"get_weather","args":{"city":"Paris"}},"thoughtSignature":"S1"},
			{"functionCall":{"id":"GEN","name":"get_weather","args":{"city":"London"}}},
			{"functionCall":{"id":"weird_id_1","name":"noargs","args":{}}}]},
		{"role":"user","parts":[
			{"functionResponse":{"id":"call_9","name":"get_weather","response":{"output":"ok"}}},
			{"functionResponse":{"id":"GEN","name":"get_weather","response":{"output":"ok"}}},
			{"functionResponse":{"id":"weird_id_1","name":"noargs","response":{"output":"ok"}}}]}]`))
}

// generatedID matches the ids this adapter makes up.
var generatedID = regexp.MustCompile(`^call_[0-9a-f]{24}$`)

// TestGeneratedCallIDsUnique: a new Provider is built on resume and on
// /provider, and a counter on it started again at call_1, so the history
// held the same id twice (which Anthropic rejects). Generated ids must
// differ across instances and calls; a server-given id is kept.
func TestGeneratedCallIDsUnique(t *testing.T) {
	body := sse(`{"candidates":[{"content":{"role":"model","parts":[` +
		`{"functionCall":{"name":"get_weather","args":{"city":"Oslo"}}},` +
		`{"functionCall":{"name":"get_weather","args":{"city":"Rome"}}},` +
		`{"functionCall":{"id":"fc_server_1","name":"get_weather","args":{"city":"Bern"}}}]},"finishReason":"STOP"}]}`)
	srv := streamServer(t, body, nil)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		p := newTestProvider(t, srv.URL+"/v1beta", nil) // a fresh instance each time, as after a resume
		resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("weather")}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 3 || calls[2].ToolCallID != "fc_server_1" {
			t.Fatalf("calls = %+v", calls)
		}
		for _, c := range calls[:2] {
			if !generatedID.MatchString(c.ToolCallID) || seen[c.ToolCallID] {
				t.Errorf("instance %d: id %q (seen before: %v)", i, c.ToolCallID, seen[c.ToolCallID])
			}
			seen[c.ToolCallID] = true
		}
	}
}

// TestRedirectsNotFollowed: Go re-sends x-goog-api-key to any host a
// redirect names, even over plain http, so no request may follow one: not
// Stream, not ListModels, not with a caller's client that would follow
// redirects (which must not be changed either).
func TestRedirectsNotFollowed(t *testing.T) {
	var stolen atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stolen.Add(1)
		if r.Header.Get("x-goog-api-key") != "" {
			t.Errorf("x-goog-api-key reached the redirect target %s", r.Host)
		}
	}))
	defer target.Close()
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	callerClient := &http.Client{} // follows redirects by default
	for _, client := range []*http.Client{nil, callerClient} {
		pr, err := New(llm.ProviderConfig{Name: "gem", Type: "gemini", Model: "gemini-test", BaseURL: origin.URL + "/v1beta",
			APIKey: testKey, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		p := pr.(*Provider)
		if p.client.CheckRedirect == nil {
			t.Errorf("provider client follows redirects (caller client %v)", client != nil)
		}
		for _, what := range []string{"stream", "list"} {
			hits.Store(0)
			if what == "stream" {
				_, err = p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil)
			} else {
				_, err = p.ListModels(context.Background())
			}
			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTemporaryRedirect || apiErr.Retryable {
				t.Errorf("%s (caller client %v): err = %v, want a non-retryable HTTP 307 error", what, client != nil, err)
			}
			if err != nil && strings.Contains(err.Error(), testKey) {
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

func TestAssemblerSignatures(t *testing.T) {
	ids := 0
	a := newAssembler(func(llm.Event) {}, func() string { ids++; return "gen" })
	for _, pt := range []part{
		{Text: "a"},
		{Text: "b", ThoughtSignature: "S1"}, // closes the block
		{Text: "c"},                         // so this starts a new one
		{Thought: true},                     // empty: ignored
		{Text: "t", Thought: true},
		{ThoughtSignature: "S2"}, // bare signature goes to the open block (thinking)
		{ThoughtSignature: "S3"}, // nothing open: kept on its own empty block
		{FunctionCall: &functionCall{Name: "f", Args: json.RawMessage(`"oops"`)}},
		{Text: "d"},
	} {
		a.addPart(pt)
	}
	jsonEqual(t, a.blocks, `[
		{"type":"text","text":"ab","meta":{"gemini.thought_signature":"S1"}},
		{"type":"text","text":"c"},
		{"type":"thinking","text":"t","meta":{"gemini.thought_signature":"S2"}},
		{"type":"text","meta":{"gemini.thought_signature":"S3"}},
		{"type":"tool_call","tool_call_id":"gen","tool_name":"f","tool_input":{},"meta":{"raw_arguments":"\"oops\""}},
		{"type":"text","text":"d"}]`)
}

func TestStreamFinishReasons(t *testing.T) {
	cases := []struct {
		reason string
		want   llm.StopReason
		info   bool
	}{
		{"STOP", llm.StopEndTurn, false},
		{"MAX_TOKENS", llm.StopMaxTokens, false},
		{"SAFETY", llm.StopOther, true},
		{"MALFORMED_FUNCTION_CALL", llm.StopOther, true},
		{"RECITATION", llm.StopOther, true},
	}
	for _, c := range cases {
		t.Run(c.reason, func(t *testing.T) {
			body := sse(`{"candidates":[{"content":{"parts":[{"text":"x"}]},"finishReason":"` + c.reason + `","finishMessage":"details"}]}`)
			srv := streamServer(t, body, nil)
			p := newTestProvider(t, srv.URL+"/v1beta", nil)
			var rec recorder
			resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StopReason != c.want {
				t.Errorf("stop = %s, want %s", resp.StopReason, c.want)
			}
			info := rec.text(llm.EventInfo)
			if c.info != (info != "") || (c.info && !strings.Contains(info, c.reason+": details")) {
				t.Errorf("info event %q", info)
			}
		})
	}
}

func TestStreamHTTPErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"object", 400, `{"error":{"code":400,"message":"API key not valid. key=` + testKey + `","status":"INVALID_ARGUMENT"}}`,
			"gem: HTTP 400: INVALID_ARGUMENT: API key not valid. key=[REDACTED]"},
		{"array", 404, `[{"error":{"code":404,"message":"models/x is not found","status":"NOT_FOUND"}}]`,
			"gem: HTTP 404: NOT_FOUND: models/x is not found"},
		{"plain", 403, `forbidden`, "gem: HTTP 403: forbidden"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			p := newTestProvider(t, srv.URL+"/v1beta", nil)
			_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil)
			var apiErr *llm.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != c.status || err.Error() != c.want {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if calls.Load() != 1 {
				t.Errorf("%d requests for a non-retryable error", calls.Load())
			}
		})
	}
}

func TestStreamRetry429(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"code":429,"message":"Resource exhausted. Please try again later.","status":"RESOURCE_EXHAUSTED"}}`)
			return
		}
		writeSSE(w, sse(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`), 64)
	}))
	defer srv.Close()
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	var rec recorder
	resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Text() != "ok" || calls.Load() != 2 {
		t.Errorf("text %q after %d calls", resp.Message.Text(), calls.Load())
	}
	if info := rec.text(llm.EventInfo); info != "retrying in 1s (HTTP 429)" {
		t.Errorf("info %q", info)
	}
}

func TestStreamDailyQuotaNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"code":429,"message":"You exceeded your current quota.\n* Quota exceeded for metric: generate_content_free_tier_requests, limit: 0, model: gemini-3.1-pro, description: Generate content requests per day limit exceeded on Free Tier.","status":"RESOURCE_EXHAUSTED"}}`)
	}))
	defer srv.Close()
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	var rec recorder
	start := time.Now()
	_, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, rec.on)
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 429 || !strings.Contains(err.Error(), "per day") {
		t.Fatalf("got %v", err)
	}
	if calls.Load() != 1 || len(rec.events) != 0 || time.Since(start) > 500*time.Millisecond {
		t.Errorf("retried: %d calls, events %v, %s", calls.Load(), rec.events, time.Since(start))
	}
}

func TestStreamErrorsInsideStream(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"error object", sse(`{"candidates":[{"content":{"parts":[{"text":"par"}]}}]}`,
			`{"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}`),
			"gem: HTTP 503: UNAVAILABLE: The model is overloaded."},
		{"no finish reason", sse(`{"candidates":[{"content":{"parts":[{"text":"par"}]}}]}`),
			"gem: stream ended unexpectedly"},
		{"empty body", "", "gem: stream ended unexpectedly"},
		{"bad json", sse(`{"candidates":[`), "gem: invalid stream data"},
		{"prompt blocked", sse(`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":5}}`),
			"gem: prompt blocked by Gemini (SAFETY)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := streamServer(t, c.body, nil)
			p := newTestProvider(t, srv.URL+"/v1beta", nil)
			resp, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil)
			var apiErr *llm.APIError
			if resp != nil || !errors.As(err, &apiErr) || !strings.HasPrefix(err.Error(), c.want) {
				t.Fatalf("got %v, %v; want %q", resp, err, c.want)
			}
		})
	}
}

func TestStreamCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, sse(`{"candidates":[{"content":{"parts":[{"text":"first"}]}}]}`), 1024)
		select { // hang like a slow model until the client goes away
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release) // runs before srv.Close, so the handler never blocks it
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.Stream(ctx, llm.Request{Messages: []llm.Message{llm.UserText("q")}}, func(e llm.Event) {
			if e.Type == llm.EventTextDelta {
				cancel()
			}
		})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return after cancel")
	}
}

func TestSetModel(t *testing.T) {
	var path atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		writeSSE(w, sse(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`), 64)
	}))
	defer srv.Close()
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	p.SetModel("models/gemini-other")
	if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := path.Load(); got != "/v1beta/models/gemini-other:streamGenerateContent" {
		t.Errorf("path %v", got)
	}
	p.SetModel("../../etc")
	if _, err := p.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil); err == nil {
		t.Error("bad model name accepted")
	}
}

func TestListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" || r.Header.Get("x-goog-api-key") != testKey || strings.Contains(r.URL.RawQuery, testKey) {
			t.Errorf("unexpected request %s", r.URL)
		}
		switch r.URL.Query().Get("pageToken") {
		case "":
			io.WriteString(w, `{"models":[
				{"name":"models/gemini-pro-latest","supportedGenerationMethods":["generateContent","countTokens"]},
				{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]}],
				"nextPageToken":"p2"}`)
		case "p2":
			io.WriteString(w, `{"models":[{"name":"models/gemini-flash-latest","supportedGenerationMethods":["generateContent"]}]}`)
		default:
			t.Errorf("bad page token")
		}
	}))
	defer srv.Close()
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	got, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "gemini-flash-latest,gemini-pro-latest" {
		t.Errorf("models %v", got)
	}
}

func TestListModelsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		io.WriteString(w, `{"error":{"code":403,"message":"Method doesn't allow unregistered callers.","status":"PERMISSION_DENIED"}}`)
	}))
	defer srv.Close()
	p := newTestProvider(t, srv.URL+"/v1beta", nil)
	_, err := p.ListModels(context.Background())
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || !strings.Contains(err.Error(), "PERMISSION_DENIED") {
		t.Fatalf("got %v", err)
	}
}
