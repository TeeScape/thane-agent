// Package anthropic is the adapter for the Anthropic Messages API
// (POST {base}/v1/messages, streamed as server-sent events).
//
// Options read from llm.ProviderConfig.Extra, all optional:
//
//	effort            low | medium | high | xhigh | max   → output_config.effort
//	thinking          adaptive | disabled | between_tools | omit
//	thinking_display  summarized | omitted | updates
//	thinking_budget   N >= 1024 → {"type":"enabled","budget_tokens":N}, for
//	                  older models that need a budget (e.g. claude-haiku-4-5)
//
// Without "thinking", models that think by default (the Claude 5 family) get
// {"type":"adaptive","display":"summarized"} so a summary of their reasoning
// streams to the UI; other models get no thinking field (the API default).
// "omit" never sends the field. The "updates" display needs a beta header,
// which is then added. Unknown Extra keys are ignored.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// DefaultModel is used when the configuration names no model.
const DefaultModel = "claude-opus-5-5"

const (
	defaultBaseURL     = "https://api.anthropic.com"
	apiVersion         = "2023-06-01"
	betaDisplayUpdates = "thinking-display-updates-2026-08-18"
	// maxRejected bounds the set of thinking blocks remembered as rejected.
	maxRejected = 10000
)

type provider struct {
	name      string
	baseURL   string // without trailing slash and without /v1
	apiKey    string // never printed: see String
	client    *http.Client
	maxTokens int // from the config; 0 = per-model default
	opts      options
	retry     llm.RetryPolicy // zero value = llm.Do defaults; tests shorten it

	mu    sync.Mutex
	model string
	// rejected holds keys (see thinkingKey) of thinking blocks the API
	// refused as bound to a different conversation; they are left out of
	// every later request so the history the model sees stays stable.
	rejected map[string]bool
}

// New builds an Anthropic provider from cfg.
func New(cfg llm.ProviderConfig) (llm.Provider, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	base = strings.TrimSuffix(base, "/v1") // accept ".../v1" too
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		// The URL itself is not echoed: it could carry credentials.
		return nil, errors.New("anthropic: invalid base_url (want https://host[:port][/path])")
	}
	if cfg.APIKey == "" && base == defaultBaseURL {
		return nil, errors.New("anthropic: an API key is required (e.g. set ANTHROPIC_API_KEY)")
	}
	if cfg.APIKey != "" && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, errors.New("anthropic: refusing to send the API key over plain http to a non-local host; use https")
	}
	opts, err := parseExtra(cfg.Extra)
	if err != nil {
		return nil, err
	}
	if cfg.MaxTokens < 0 {
		return nil, errors.New("anthropic: max_tokens must not be negative")
	}
	p := &provider{
		name:      cfg.Name,
		baseURL:   base,
		apiKey:    cfg.APIKey,
		client:    cfg.HTTPClient,
		maxTokens: cfg.MaxTokens,
		opts:      opts,
		model:     cfg.Model,
		rejected:  map[string]bool{},
	}
	if p.name == "" {
		p.name = "anthropic"
	}
	if p.model == "" {
		p.model = DefaultModel
	}
	if p.client == nil {
		p.client = llm.NewHTTPClient()
	}
	return p, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *provider) Name() string { return p.name }
func (p *provider) Type() string { return "anthropic" }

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

// String and GoString keep the API key out of %v / %#v output.
func (p *provider) String() string   { return "anthropic provider " + strconv.Quote(p.name) }
func (p *provider) GoString() string { return p.String() }

// Stream performs one Messages call.
func (p *provider) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	emit := func(e llm.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	model := p.Model()
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens(model)
	}
	b, err := buildRequest(model, maxTokens, p.opts, req, p.isRejected)
	if err != nil {
		return nil, err
	}
	resp, err := p.post(ctx, b, emit)
	if err != nil && b.thinking > 0 && isThinkingRejected(err) {
		// Thinking blocks are bound to the conversation that produced them;
		// after the history was edited (e.g. a changed system prompt) the API
		// refuses them. The documented recovery: send the history without
		// them, once. They stay left out of later requests too.
		p.reject(req.Messages)
		emit(llm.Event{Type: llm.EventInfo, Text: "the API refused earlier thinking blocks; retrying without them"})
		if b, err = buildRequest(model, maxTokens, p.opts, req, p.isRejected); err != nil {
			return nil, err
		}
		resp, err = p.post(ctx, b, emit)
	}
	if err != nil {
		return nil, err
	}
	return p.read(ctx, resp.Body, emit)
}

// post sends the request with llm.Do (retries, error mapping, redaction).
func (p *provider) post(ctx context.Context, b built, emit func(llm.Event)) (*http.Response, error) {
	build := func(ctx context.Context) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(b.body))
		if err != nil {
			return nil, err
		}
		p.setHeaders(r)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "text/event-stream")
		if len(b.betas) > 0 {
			r.Header.Set("anthropic-beta", strings.Join(b.betas, ","))
		}
		return r, nil
	}
	onRetry := func(_ int, wait time.Duration, err error) {
		why := "connection error"
		var apiErr *llm.APIError
		if errors.As(err, &apiErr) && apiErr.Status != 0 {
			why = fmt.Sprintf("HTTP %d", apiErr.Status)
		}
		emit(llm.Event{Type: llm.EventInfo, Text: fmt.Sprintf("retrying in %s (%s)", roundWait(wait), why)})
	}
	return llm.Do(ctx, p.client, p.name, p.retry, build, errorMessage, onRetry, p.apiKey)
}

func (p *provider) setHeaders(r *http.Request) {
	if p.apiKey != "" {
		r.Header.Set("x-api-key", p.apiKey)
	}
	r.Header.Set("anthropic-version", apiVersion)
	r.Header.Set("User-Agent", "thane")
}

// read consumes the event stream. Cancelling ctx closes the body, which
// unblocks the reader at once.
func (p *provider) read(ctx context.Context, body io.ReadCloser, emit func(llm.Event)) (*llm.Response, error) {
	defer body.Close()
	stop := context.AfterFunc(ctx, func() { body.Close() })
	defer stop()

	s := newStream(p.name, p.apiKey, emit)
	err := llm.ReadSSE(body, s.handle)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && !errors.Is(err, errDone) {
		var apiErr *llm.APIError
		if errors.As(err, &apiErr) {
			return nil, apiErr
		}
		return nil, fmt.Errorf("%s: reading stream: %s", p.name, llm.Redact(err.Error(), p.apiKey))
	}
	if !s.done {
		return nil, &llm.APIError{Provider: p.name, Message: "stream ended unexpectedly", Retryable: true}
	}
	return s.response(), nil
}

// ListModels returns the model ids the key can use, newest first.
func (p *provider) ListModels(ctx context.Context) ([]string, error) {
	var ids []string
	after := ""
	for page := 0; page < 20; page++ { // 20 pages of 1000: far more than exist
		q := url.Values{"limit": {"1000"}}
		if after != "" {
			q.Set("after_id", after)
		}
		target := p.baseURL + "/v1/models?" + q.Encode()
		build := func(ctx context.Context) (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				return nil, err
			}
			p.setHeaders(r)
			return r, nil
		}
		resp, err := llm.Do(ctx, p.client, p.name, p.retry, build, errorMessage, nil, p.apiKey)
		if err != nil {
			return nil, err
		}
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: decoding model list: %v", p.name, err)
		}
		for _, m := range list.Data {
			if m.ID != "" {
				ids = append(ids, m.ID)
			}
		}
		if !list.HasMore || list.LastID == "" || list.LastID == after {
			break
		}
		after = list.LastID
	}
	return ids, nil
}

// isRejected reports whether b is a thinking block the API refused before.
func (p *provider) isRejected(b llm.Block) bool {
	k := thinkingKey(b)
	if k == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rejected[k]
}

// reject remembers every thinking block of msgs as refused.
func (p *provider) reject(msgs []llm.Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if k := thinkingKey(b); k != "" && len(p.rejected) < maxRejected {
				p.rejected[k] = true
			}
		}
	}
}

// isThinkingRejected recognises the 400 the API returns for a thinking block
// whose signature does not verify ("Invalid `signature` in `thinking`
// block ...").
func isThinkingRejected(err error) bool {
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		return false
	}
	m := strings.ToLower(apiErr.Message)
	return strings.Contains(m, "signature") && strings.Contains(m, "thinking")
}

// errorMessage extracts "type: message" from an API error body
// ({"type":"error","error":{"type":...,"message":...}}); "" lets llm.Do fall
// back to the raw body.
func errorMessage(body []byte) string {
	var e struct {
		Error apiError `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	msg := strings.TrimSpace(e.Error.Message)
	if e.Error.Type != "" {
		msg = strings.TrimSpace(e.Error.Type + ": " + msg)
	}
	return msg
}

func roundWait(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second)
	}
	return d.Round(time.Millisecond)
}

// ---- options and per-model defaults ----

type options struct {
	effort   string
	thinking string
	display  string
	budget   int
}

func parseExtra(extra map[string]string) (options, error) {
	o := options{
		effort:   strings.TrimSpace(extra["effort"]),
		thinking: strings.TrimSpace(extra["thinking"]),
		display:  strings.TrimSpace(extra["thinking_display"]),
	}
	switch o.effort {
	case "", "low", "medium", "high", "xhigh", "max":
	default:
		return o, fmt.Errorf("anthropic: unknown effort %q (want low, medium, high, xhigh or max)", o.effort)
	}
	switch o.thinking {
	case "", "adaptive", "disabled", "between_tools", "omit":
	default:
		return o, fmt.Errorf("anthropic: unknown thinking %q (want adaptive, disabled, between_tools or omit)", o.thinking)
	}
	switch o.display {
	case "", "summarized", "omitted", "updates":
	default:
		return o, fmt.Errorf("anthropic: unknown thinking_display %q (want summarized, omitted or updates)", o.display)
	}
	if s := strings.TrimSpace(extra["thinking_budget"]); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1024 {
			return o, fmt.Errorf("anthropic: thinking_budget must be a whole number >= 1024")
		}
		o.budget = n
	}
	return o, nil
}

// thinkingFor returns the request's thinking field (nil = omit it).
func (o options) thinkingFor(model string) *apiThinking {
	switch {
	case o.budget > 0:
		return &apiThinking{Type: "enabled", BudgetTokens: o.budget}
	case o.thinking == "omit":
		return nil
	case o.thinking == "disabled" || o.thinking == "between_tools":
		return &apiThinking{Type: o.thinking}
	case o.thinking == "adaptive" || o.display != "" || thinksByDefault(model):
		t := &apiThinking{Type: "adaptive", Display: o.display}
		if t.Display == "" && acceptsDisplay(model) {
			t.Display = "summarized" // otherwise these models stream empty thinking
		}
		return t
	}
	return nil
}

// family returns the model id from "claude-" on, so platform-prefixed ids
// ("us.anthropic.claude-opus-5-5") are recognised too.
func family(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.Index(m, "claude-"); i >= 0 {
		return m[i:]
	}
	return m
}

func hasPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// thinksByDefault: models that run adaptive thinking when the request has no
// thinking field (the Claude 5 family).
func thinksByDefault(model string) bool {
	return hasPrefix(family(model), "claude-opus-5", "claude-sonnet-5", "claude-haiku-5",
		"claude-fable-5", "claude-mythos-5")
}

// acceptsDisplay: models known to take thinking.display (their default is
// "omitted", which streams empty thinking).
func acceptsDisplay(model string) bool {
	return thinksByDefault(model) || hasPrefix(family(model), "claude-opus-4-7", "claude-opus-4-8")
}

// defaultMaxTokens is max_tokens when neither the request nor the config
// sets it. Responses always stream, so current models get room for long
// thinking plus a long answer (their limit is 64K-128K); older models get
// their own output limits.
func defaultMaxTokens(model string) int {
	f := family(model)
	switch {
	case hasPrefix(f, "claude-3-opus", "claude-3-sonnet", "claude-3-haiku"):
		return 4096
	case hasPrefix(f, "claude-3-5-"):
		return 8192
	case hasPrefix(f, "claude-opus-4-0", "claude-opus-4-1", "claude-opus-4-2"): // Opus 4 (claude-opus-4-20250514) and 4.1
		return 32000
	case strings.HasPrefix(f, "claude-"):
		return 64000
	}
	return 16000 // a non-Claude model behind an Anthropic-compatible endpoint
}
