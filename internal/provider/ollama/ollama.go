// Package ollama is the adapter for an Ollama server (normally local),
// using its native POST /api/chat endpoint, which streams one JSON object
// per line.
//
// Options in cfg.Extra:
//
//	think   "true" or "false", or a level ("low", "medium", "high", "max"):
//	        sent as the request's "think" field (thinking models only;
//	        other models answer HTTP 400).
//	local_only  "true": refuse any model that is not installed on the
//	        server itself (Ollama cloud models forward the conversation to
//	        another host). Used by private jobs.
//
// cfg.ContextWindow becomes options.num_ctx (default DefaultContextWindow,
// because Ollama's own default is small and silently drops the start of
// long prompts) and the max-tokens setting becomes options.num_predict.
// Ollama answers HTTP 200 even when it drops the oldest messages, so the
// agent must compact against the same window: whoever builds the agent
// uses DefaultContextWindow when the config sets no context_window.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// DefaultModel is empty: when no model is configured, the first installed
// model that can chat (preferring ones that support tools) is used.
const DefaultModel = ""

// DefaultContextWindow is the num_ctx sent when the config sets no
// context_window (cfg.ContextWindow <= 0). The agent must use the same
// value for compaction, or Ollama silently drops the start of the history
// once it grows past this size.
const DefaultContextWindow = 16384

const (
	defaultBaseURL = "http://127.0.0.1:11434"
	defaultNumCtx  = DefaultContextWindow

	// metaThinking marks thinking blocks produced by this adapter. Only
	// those are sent back to Ollama; reasoning from other providers is
	// dropped.
	metaThinking = "ollama.thinking"
)

type provider struct {
	name      string
	baseURL   string // without trailing slash
	shownURL  string // baseURL with any password masked, for messages
	apiKey    string // optional bearer token; never printed
	numCtx    int
	maxTokens int
	think     any // nil (not sent), bool or string
	localOnly bool
	client    *http.Client
	retry     llm.RetryPolicy

	mu    sync.Mutex
	model string
}

// New builds an Ollama provider. It makes no network calls.
func New(cfg llm.ProviderConfig) (llm.Provider, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("ollama: invalid base_url (want e.g. http://127.0.0.1:11434)")
	}
	p := &provider{
		name:      cfg.Name,
		baseURL:   base,
		shownURL:  u.Redacted(),
		apiKey:    cfg.APIKey,
		numCtx:    cfg.ContextWindow,
		maxTokens: cfg.MaxTokens,
		client:    cfg.HTTPClient,
		// A local server that is down will not come back within seconds,
		// so retry less than the default.
		retry: llm.RetryPolicy{MaxRetries: 2},
		model: strings.TrimSpace(cfg.Model),
	}
	if p.numCtx <= 0 {
		p.numCtx = defaultNumCtx
	}
	if p.client == nil {
		p.client = newHTTPClient()
	}
	// Never follow redirects, also with a caller's client (copied, not
	// changed): a redirect would carry the request, and with a port or
	// scheme change on the same host even the Authorization header, to
	// another endpoint. llm.Do does the same; this also covers any request
	// that might bypass it.
	p.client = llm.NoRedirect(p.client)
	p.localOnly = strings.EqualFold(strings.TrimSpace(cfg.Extra["local_only"]), "true")
	switch v := strings.ToLower(strings.TrimSpace(cfg.Extra["think"])); v {
	case "":
	case "true":
		p.think = true
	case "false":
		p.think = false
	default:
		p.think = v // a level; Ollama validates it
	}
	return p, nil
}

// newHTTPClient is llm.NewHTTPClient without the response-header timeout.
// Ollama sends no bytes, not even headers, until the model has evaluated
// the whole prompt and produced its first chunk; with tools offered, a
// tool call arrives as one chunk after the entire call has been generated.
// On a CPU that easily takes more than the default five minutes (a long
// write_file call, or a large uncached prompt after a resume), and a
// timeout there would only be retried, regenerating the same answer. The
// dial and TLS timeouts stay; the user cancels a slow call with ctx.
func newHTTPClient() *http.Client {
	c := llm.NewHTTPClient()
	if t, ok := c.Transport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = 0
		c.Transport = t
	}
	return c
}

func (p *provider) Name() string { return p.name }
func (p *provider) Type() string { return "ollama" }

func (p *provider) Model() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model
}

func (p *provider) SetModel(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.model = strings.TrimSpace(model)
}

// label names the provider in error messages.
func (p *provider) label() string {
	if p.name != "" {
		return p.name
	}
	return "ollama"
}

// Stream performs one /api/chat call.
func (p *provider) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	emit := func(e llm.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	model, err := p.ensureModel(ctx, emit)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(p.chatRequest(model, req))
	if err != nil {
		return nil, fmt.Errorf("%s: encoding request: %w", p.label(), err)
	}
	resp, err := p.do(ctx, http.MethodPost, "/api/chat", body, emit)
	if err != nil {
		return nil, p.explain(err, model)
	}
	defer resp.Body.Close()
	// Closing the body unblocks a pending read as soon as ctx is cancelled.
	stop := context.AfterFunc(ctx, func() { resp.Body.Close() })
	defer stop()

	s := newStream(req.Tools, emit)
	err = llm.ReadNDJSON(resp.Body, func(line []byte) error {
		var c chatChunk
		if err := json.Unmarshal(line, &c); err != nil {
			return fmt.Errorf("%s: malformed stream line: %v", p.label(), err)
		}
		if c.Error != "" {
			return &llm.APIError{Provider: p.label(), Message: llm.Redact(c.Error, p.apiKey)}
		}
		s.add(&c)
		if s.done {
			return errDone // ignore anything after the final chunk
		}
		return nil
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && err != errDone {
		return nil, err
	}
	if !s.done {
		return nil, fmt.Errorf("%s: stream ended unexpectedly", p.label())
	}
	return s.finish(), nil
}

var errDone = errors.New("done")

// chatChunk is one line of the /api/chat stream.
type chatChunk struct {
	Message struct {
		Content   string     `json:"content"`
		Thinking  string     `json:"thinking"`
		ToolCalls []toolCall `json:"tool_calls"`
	} `json:"message"`
	Done                  bool   `json:"done"`
	DoneReason            string `json:"done_reason"`
	PromptEvalCount       int    `json:"prompt_eval_count"`
	PromptEvalCachedCount int    `json:"prompt_eval_cached_count"`
	EvalCount             int    `json:"eval_count"`
	Error                 string `json:"error"`
}

// ensureModel returns the configured model or, when none is set, picks an
// installed one and remembers it.
func (p *provider) ensureModel(ctx context.Context, emit func(llm.Event)) (string, error) {
	if p.localOnly {
		return p.localModel(ctx, emit)
	}
	if m := p.Model(); m != "" {
		return m, nil
	}
	models, err := p.tags(ctx, emit)
	if err != nil {
		return "", err
	}
	picked := pickModel(models)
	m := picked.name()
	if m == "" {
		return "", fmt.Errorf("%s: no models are installed on the Ollama server at %s; install one with `ollama pull <model>` (e.g. `ollama pull qwen2.5:7b`)",
			p.label(), p.shownURL)
	}
	p.mu.Lock()
	won := p.model == ""
	if won {
		p.model = m
	}
	m = p.model
	p.mu.Unlock()
	info := "no model configured; using " + m
	if won && picked.remote() {
		// Only remote models qualified: say plainly that the conversation
		// leaves this machine.
		where := "a remote service"
		if picked.RemoteHost != "" {
			where = picked.RemoteHost
		}
		info += fmt.Sprintf(" (a cloud model: Ollama sends the conversation to %s; "+
			"install a local model with `ollama pull <model>` or choose one with /model)", where)
	}
	emit(llm.Event{Type: llm.EventInfo, Text: info})
	return m, nil
}

// localModel is ensureModel for local_only: on every call it checks the
// server's model list, so the model (configured or picked) is one that is
// installed there and not a cloud model. A name the server does not list
// is refused too, because Ollama could fetch or forward it.
func (p *provider) localModel(ctx context.Context, emit func(llm.Event)) (string, error) {
	models, err := p.tags(ctx, emit)
	if err != nil {
		return "", err
	}
	var local []tagModel
	for _, m := range models {
		if !m.remote() {
			local = append(local, m)
		}
	}
	want := p.Model()
	if want == "" {
		m := pickModel(local).name()
		if m == "" {
			return "", fmt.Errorf("%s: no local model is installed on the Ollama server at %s (cloud models are not allowed here); install one with `ollama pull <model>`",
				p.label(), p.shownURL)
		}
		p.mu.Lock()
		if p.model == "" {
			p.model = m
		}
		p.mu.Unlock()
		return m, nil
	}
	for _, m := range models {
		if sameModel(m.name(), want) {
			if m.remote() {
				return "", fmt.Errorf("%s: model %s is an Ollama cloud model, which sends the conversation off this machine; it is not allowed here", p.label(), want)
			}
			return want, nil
		}
	}
	return "", fmt.Errorf("%s: model %s is not installed on the Ollama server at %s; install it with `ollama pull %s`", p.label(), want, p.shownURL, want)
}

// sameModel compares model names the way Ollama does, where a name
// without a tag means ":latest".
func sameModel(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		if i := strings.LastIndex(s, "/"); !strings.Contains(s[i+1:], ":") {
			s += ":latest"
		}
		return s
	}
	return norm(a) == norm(b)
}

// tagModel is one entry of GET /api/tags.
type tagModel struct {
	Name         string   `json:"name"`
	Model        string   `json:"model"`
	Capabilities []string `json:"capabilities"`
	// Set for cloud models, which Ollama lists among the local ones but
	// runs by forwarding the conversation to another host (ollama.com).
	RemoteModel string `json:"remote_model"`
	RemoteHost  string `json:"remote_host"`
}

// name is the model's name ("" when the entry has none).
func (m tagModel) name() string {
	if m.Name != "" {
		return m.Name
	}
	return m.Model
}

// remote reports whether the model runs on another host. Besides the
// remote_* fields, the "-cloud" tag suffix Ollama uses for its cloud
// models counts, in case a server version leaves those fields out.
func (m tagModel) remote() bool {
	if m.RemoteHost != "" || m.RemoteModel != "" {
		return true
	}
	n := strings.ToLower(m.name())
	// The tag follows the last ':' (a registry host may carry a port).
	return strings.HasSuffix(n, "-cloud") || strings.HasSuffix(n, ":cloud")
}

// tags lists the installed models, in the server's order (newest first).
func (p *provider) tags(ctx context.Context, emit func(llm.Event)) ([]tagModel, error) {
	resp, err := p.do(ctx, http.MethodGet, "/api/tags", nil, emit)
	if err != nil {
		return nil, p.explain(err, "")
	}
	defer resp.Body.Close()
	var list struct {
		Models []tagModel `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%s: reading model list: %v", p.label(), err)
	}
	return list.Models, nil
}

// pickModel returns the model to use when none is configured (zero value:
// none can chat). Local models always win over remote (cloud) ones, since
// a user who chose Ollama usually wants the conversation to stay on the
// machine: the first local model that can chat and call tools, else the
// first local one that can chat, and only then the same two choices among
// remote models. Models without a capabilities list (older servers) are
// assumed to chat. A remote model the user names explicitly is not
// affected.
func pickModel(models []tagModel) tagModel {
	has := func(caps []string, c string) bool {
		for _, x := range caps {
			if x == c {
				return true
			}
		}
		return false
	}
	var best [4]*tagModel // local+tools, local chat, remote+tools, remote chat
	for i := range models {
		m := &models[i]
		if m.name() == "" {
			continue
		}
		rank := 1 // can chat (or no capabilities list)
		if len(m.Capabilities) > 0 {
			if !has(m.Capabilities, "completion") {
				continue // e.g. embedding-only models
			}
			if has(m.Capabilities, "tools") {
				rank = 0
			}
		}
		if m.remote() {
			rank += 2
		}
		if best[rank] == nil {
			best[rank] = m
		}
	}
	for _, m := range best {
		if m != nil {
			return *m
		}
	}
	return tagModel{}
}

// ListModels implements llm.ModelLister.
func (p *provider) ListModels(ctx context.Context) ([]string, error) {
	models, err := p.tags(ctx, func(llm.Event) {})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		if name := m.name(); name != "" {
			out = append(out, name)
		}
	}
	return out, nil
}

// do sends one request through llm.Do (retries, *llm.APIError, redaction).
// body nil means no request body.
func (p *provider) do(ctx context.Context, method, path string, body []byte, emit func(llm.Event)) (*http.Response, error) {
	build := func(ctx context.Context) (*http.Request, error) {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		r, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, rd)
		if err != nil {
			return nil, err
		}
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		if p.apiKey != "" {
			r.Header.Set("Authorization", "Bearer "+p.apiKey)
		}
		return r, nil
	}
	onRetry := func(attempt int, wait time.Duration, err error) {
		why := "connection error"
		var ae *llm.APIError
		if errors.As(err, &ae) && ae.Status != 0 {
			why = fmt.Sprintf("HTTP %d", ae.Status)
		}
		emit(llm.Event{Type: llm.EventInfo, Text: fmt.Sprintf("retrying in %s (%s)", roundWait(wait), why)})
	}
	return llm.Do(ctx, p.client, p.label(), p.retry, build, errorMessage, onRetry, p.apiKey)
}

func roundWait(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(time.Millisecond)
	}
	return d.Round(time.Second)
}

// errorMessage extracts Ollama's {"error": "..."} body.
func errorMessage(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil {
		return strings.TrimSpace(e.Error)
	}
	return ""
}

// explain adds a hint to the errors users are likely to hit. model may be
// "" (listing models).
func (p *provider) explain(err error, model string) error {
	var ae *llm.APIError
	if !errors.As(err, &ae) {
		return err
	}
	e := *ae
	low := strings.ToLower(e.Message)
	switch {
	case e.Status == 0 && dialFailed(low):
		e.Message += fmt.Sprintf(" (is Ollama running at %s? start it with `ollama serve`)", p.shownURL)
	case e.Status == http.StatusNotFound && strings.Contains(low, "model") && strings.Contains(low, "not found"):
		e.Message += fmt.Sprintf(" (install it with `ollama pull %s`, or choose an installed model with /model)", model)
	case strings.Contains(low, "does not support tools"):
		e.Message = fmt.Sprintf("model %q does not support tools (function calling), which thane needs; "+
			"choose a tool-capable model such as qwen2.5 or llama3.1 (`ollama show <model>` lists its capabilities)", model)
	case strings.Contains(low, "does not support thinking"):
		e.Message += ` (remove "think" from this provider's extra settings)`
	}
	return &e
}

// dialFailed reports whether a lowercased connection-error message says
// that no connection could be made at all. Only then is "is Ollama
// running?" a useful hint; a reset or timeout means a server did answer.
func dialFailed(low string) bool {
	return strings.Contains(low, "connection refused") || strings.Contains(low, "no such host") ||
		strings.Contains(low, "dial tcp") || strings.Contains(low, "dial unix")
}
