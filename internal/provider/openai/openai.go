// Package openai is the adapter for the OpenAI Chat Completions API
// (POST {base}/chat/completions, streamed as server-sent events). It also
// works with OpenAI-compatible servers (vLLM, llama.cpp, LM Studio, Ollama's
// /v1, OpenRouter, ...): set a custom base URL; the API key is optional.
//
// Options read from llm.ProviderConfig.Extra (all optional):
//
//	system_role       "system" (default) or "developer": role of the system prompt
//	max_tokens_field  "max_completion_tokens" (default) or "max_tokens"
//	reasoning_effort  sent as reasoning_effort (e.g. "low", "medium", "high")
//
// Other Extra keys are ignored.
//
// Reasoning a server streams as delta.reasoning_content (DeepSeek-style) is
// kept as a thinking block and sent back as reasoning_content on later
// requests, which DeepSeek's thinking mode requires, but only to the same
// base URL and model that produced it. Other thinking is never sent.
package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// DefaultModel is used when the config names no model. OpenAI's models page
// (https://developers.openai.com/api/docs/models, checked 2026-12-10) calls
// gpt-6.2-astra its flagship for complex reasoning and coding; it supports
// Chat Completions, streaming and function calling.
const DefaultModel = "gpt-6.2-astra"

// DefaultBaseURL is used when the config names no base URL.
const DefaultBaseURL = "https://api.openai.com/v1"

type provider struct {
	name       string
	baseURL    string // no trailing slash
	apiKey     string // never logged; handed to llm.Do / llm.Redact only
	maxTokens  int
	systemRole string // "system" or "developer"
	maxField   string // "max_completion_tokens" or "max_tokens"
	effort     string // reasoning_effort, "" = not sent
	client     *http.Client
	retry      llm.RetryPolicy // zero = llm.Do defaults (tests shorten it)
	limit      int             // response size limit; 0 = maxResponseBytes (tests lower it)

	mu    sync.Mutex // guards model
	model string
}

// New builds an OpenAI (or OpenAI-compatible) provider.
func New(cfg llm.ProviderConfig) (llm.Provider, error) {
	name := cfg.Name
	if name == "" {
		name = "openai"
	}
	base, err := parseBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	p := &provider{
		name:      name,
		baseURL:   base,
		apiKey:    cfg.APIKey,
		maxTokens: cfg.MaxTokens,
		effort:    strings.TrimSpace(cfg.Extra["reasoning_effort"]),
		client:    cfg.HTTPClient,
		model:     strings.TrimSpace(cfg.Model),
	}
	if p.model == "" {
		p.model = DefaultModel
	}
	if p.client == nil {
		p.client = llm.NewHTTPClient()
	}
	switch r := cfg.Extra["system_role"]; r {
	case "", "system":
		p.systemRole = "system"
	case "developer":
		p.systemRole = "developer"
	default:
		return nil, fmt.Errorf("%s: extra.system_role must be \"system\" or \"developer\", not %q", name, r)
	}
	switch f := cfg.Extra["max_tokens_field"]; f {
	case "", "max_completion_tokens":
		p.maxField = "max_completion_tokens"
	case "max_tokens":
		p.maxField = "max_tokens"
	default:
		return nil, fmt.Errorf("%s: extra.max_tokens_field must be \"max_completion_tokens\" or \"max_tokens\", not %q", name, f)
	}
	return p, nil
}

// parseBaseURL checks a configured base URL and returns it without a
// trailing slash. Error messages never echo the URL: it could hold
// credentials.
func parseBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultBaseURL, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("base_url must be an http:// or https:// URL")
	}
	if u.User != nil {
		return "", errors.New("base_url must not contain credentials; configure the API key instead")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("base_url must not contain a query or fragment")
	}
	return strings.TrimRight(raw, "/"), nil
}

// originOf identifies where reasoning_content came from by a short hash of
// the base URL and the model. It is stored with the reasoning in the
// history (and so in session files), hence a hash rather than the URL
// itself. The model is part of it because one base URL can front several
// upstream servers (LiteLLM, one-api and similar gateways): after /model
// picks another upstream, a strict one such as api.openai.com may reject
// the unknown field.
func originOf(baseURL, model string) string {
	sum := sha256.Sum256([]byte(baseURL + "\x00" + model))
	return "u" + hex.EncodeToString(sum[:8])
}

func (p *provider) Name() string { return p.name }
func (p *provider) Type() string { return "openai" }

func (p *provider) Model() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model
}

func (p *provider) SetModel(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.model = strings.TrimSpace(model)
	if p.model == "" {
		p.model = DefaultModel
	}
}

// newRequest builds one HTTP request. The Authorization header is set only
// when a key is configured: local compatible servers often need none.
func (p *provider) newRequest(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	return req, nil
}

// apiError builds a redacted *llm.APIError for problems found after the
// HTTP status was already 200 (errors inside the stream, bad data).
func (p *provider) apiError(msg string) error {
	return &llm.APIError{Provider: p.name, Message: llm.Redact(msg, p.apiKey)}
}

// Stream sends one chat completion request and assembles the streamed reply.
func (p *provider) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	if onEvent == nil {
		onEvent = func(llm.Event) {}
	}
	cr := p.buildRequest(req)
	body, err := json.Marshal(cr)
	if err != nil {
		return nil, fmt.Errorf("%s: encoding request: %w", p.name, err)
	}
	resp, err := llm.Do(ctx, p.client, p.name, p.retry,
		func(ctx context.Context) (*http.Request, error) {
			r, err := p.newRequest(ctx, http.MethodPost, "/chat/completions", body)
			if err == nil {
				r.Header.Set("Accept", "text/event-stream")
			}
			return r, err
		},
		errorMessage, retryNotice(onEvent), p.apiKey)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Closing the body is what unblocks a read waiting on a silent server.
	stop := context.AfterFunc(ctx, func() { resp.Body.Close() })
	defer stop()

	out, err := p.readStream(resp, onEvent, originOf(p.baseURL, cr.Model))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return out, nil
}

// errDone stops llm.ReadSSE at the "data: [DONE]" terminator.
var errDone = errors.New("done")

// readStream consumes the SSE body until "data: [DONE]". origin
// (originOf) tags the reasoning_content it receives.
func (p *provider) readStream(resp *http.Response, onEvent func(llm.Event), origin string) (*llm.Response, error) {
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		// Some compatible servers answer 200 with a JSON error, not a stream.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		msg := errorMessage(b)
		if msg == "" {
			msg = "expected an event stream but the server sent JSON"
		}
		return nil, p.apiError(msg)
	}
	a := newAssembler(onEvent, origin)
	if p.limit > 0 {
		a.limit = p.limit
	}
	err := llm.ReadSSE(resp.Body, func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		switch {
		case data == "[DONE]":
			return errDone
		case data == "":
			return nil
		case ev.Event == "error": // some compatible servers name the event
			return p.apiError("error in stream: " + describeError(data))
		}
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return p.apiError("invalid data in stream: " + err.Error())
		}
		if present(c.Error) { // OpenAI sends {"error":{...}} as plain data
			return p.apiError("error in stream: " + describeError(data))
		}
		return a.add(&c)
	})
	switch {
	case errors.Is(err, errDone):
		return a.response(), nil
	case errors.Is(err, errTooLarge):
		return nil, p.apiError(fmt.Sprintf("the response exceeds %d bytes; stopped reading it", a.limit))
	case err == nil:
		return nil, p.apiError("stream ended unexpectedly (no [DONE])")
	default:
		var apiErr *llm.APIError
		if errors.As(err, &apiErr) {
			return nil, err
		}
		return nil, p.apiError("reading stream: " + err.Error())
	}
}

// ListModels lists the model ids the endpoint offers (GET {base}/models).
func (p *provider) ListModels(ctx context.Context) ([]string, error) {
	policy := p.retry
	if policy.MaxRetries == 0 {
		policy.MaxRetries = 1 // a listing is interactive: fail fast
	}
	resp, err := llm.Do(ctx, p.client, p.name, policy,
		func(ctx context.Context) (*http.Request, error) {
			return p.newRequest(ctx, http.MethodGet, "/models", nil)
		},
		errorMessage, nil, p.apiKey)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&list); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, p.apiError("invalid model list: " + err.Error())
	}
	ids := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// errorMessage extracts the message from an OpenAI-style error body,
// {"error":{"message":"...","type":"...","code":"..."}} or {"error":"..."}.
// It returns "" for anything else (llm.Do then shows the raw body).
func errorMessage(body []byte) string {
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil || !present(env.Error) {
		return ""
	}
	var s string
	if json.Unmarshal(env.Error, &s) == nil {
		return s
	}
	var e struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
	}
	if json.Unmarshal(env.Error, &e) != nil {
		return ""
	}
	// code is a string at OpenAI but a number at some compatible servers.
	kind := strings.Trim(string(e.Code), `"`)
	if kind == "" || kind == "null" {
		kind = e.Type
	}
	switch {
	case e.Message == "":
		return kind
	case kind == "":
		return e.Message
	}
	return e.Message + " (" + kind + ")"
}

// describeError turns the data of an in-stream error into a message.
func describeError(data string) string {
	if msg := errorMessage([]byte(data)); msg != "" {
		return msg
	}
	return truncate(data, 1000)
}

// present reports whether a raw JSON field was sent with a non-null value.
func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

// retryNotice reports llm.Do's retries as EventInfo, e.g.
// "retrying in 4s (HTTP 429)".
func retryNotice(onEvent func(llm.Event)) func(int, time.Duration, error) {
	return func(_ int, wait time.Duration, err error) {
		why := "connection error"
		var apiErr *llm.APIError
		if errors.As(err, &apiErr) && apiErr.Status != 0 {
			why = fmt.Sprintf("HTTP %d", apiErr.Status)
		}
		if wait >= time.Second {
			wait = wait.Round(time.Second)
		} else {
			wait = wait.Round(time.Millisecond)
		}
		onEvent(llm.Event{Type: llm.EventInfo, Text: fmt.Sprintf("retrying in %s (%s)", wait, why)})
	}
}

// truncate cuts s to at most n bytes (for server text quoted in errors).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
