// Package gemini is the Google Gemini adapter. It talks to the
// generateContent API with server-sent events:
//
//	POST {base}/models/{model}:streamGenerateContent?alt=sse
//
// The API key travels only in the x-goog-api-key header (never in the URL,
// so it cannot end up in logged URLs or error messages).
//
// Options in ProviderConfig.Extra:
//
//	thinking_level    thinkingConfig.thinkingLevel ("low", "high", ...; Gemini 3+)
//	thinking_budget   thinkingConfig.thinkingBudget (integer; Gemini 2.5)
//	include_thoughts  "false" turns off thought summaries (default on)
package gemini

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// DefaultModel is used when the config names no model. It is the Flash
// alias because free-tier keys get a quota of 0 for the Pro models; users
// with a paid key can set "model": "gemini-pro-latest" in the config.
const DefaultModel = "gemini-flash-latest"

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// Provider implements llm.Provider and llm.ModelLister for Gemini.
type Provider struct {
	name      string
	baseURL   string
	apiKey    string
	maxTokens int
	thinking  *thinkingConfig // nil = send no thinkingConfig
	client    *http.Client

	mu    sync.Mutex
	model string
}

// New builds a Gemini provider from cfg.
func New(cfg llm.ProviderConfig) (llm.Provider, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("gemini: invalid base URL %q (want http(s)://host/path)", llm.Redact(base, cfg.APIKey))
	}
	if cfg.APIKey == "" && base == defaultBaseURL {
		return nil, errors.New("gemini: no API key (set GEMINI_API_KEY)")
	}
	if cfg.APIKey != "" && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, errors.New("gemini: refusing to send the API key over plain http to a non-local host; use https")
	}
	thinking, err := thinkingFromExtra(cfg.Extra)
	if err != nil {
		return nil, err
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}
	// Never follow redirects, also with a caller's client (copied, not
	// changed): Go re-sends custom headers such as x-goog-api-key to
	// whatever host a redirect names, even over plain http. llm.Do does the
	// same; this also covers any request that might bypass it.
	client := llm.NoRedirect(cfg.HTTPClient)
	return &Provider{
		name:      cfg.Name,
		baseURL:   base,
		apiKey:    cfg.APIKey,
		maxTokens: cfg.MaxTokens,
		thinking:  thinking,
		client:    client,
		model:     model,
	}, nil
}

// thinkingFromExtra reads the thinking options documented on the package.
func thinkingFromExtra(extra map[string]string) (*thinkingConfig, error) {
	tc := &thinkingConfig{IncludeThoughts: true}
	if v, ok := extra["include_thoughts"]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("gemini: extra include_thoughts: want true or false, got %q", v)
		}
		tc.IncludeThoughts = b
	}
	tc.ThinkingLevel = strings.TrimSpace(extra["thinking_level"])
	if v := strings.TrimSpace(extra["thinking_budget"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("gemini: extra thinking_budget: want an integer, got %q", v)
		}
		tc.ThinkingBudget = &n
	}
	if !tc.IncludeThoughts && tc.ThinkingLevel == "" && tc.ThinkingBudget == nil {
		return nil, nil
	}
	return tc, nil
}

// Name returns the configured provider name.
func (p *Provider) Name() string { return p.name }

// Type returns "gemini".
func (p *Provider) Type() string { return "gemini" }

// Model returns the current model id.
func (p *Provider) Model() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model
}

// SetModel changes the model used by later Stream calls.
func (p *Provider) SetModel(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.model = model
}

// label names the provider in errors.
func (p *Provider) label() string {
	if p.name != "" {
		return p.name
	}
	return "gemini"
}

// newCallID returns "call_" and 24 random hex digits, for a function call
// that came without an id (models before Gemini 3). Ids must be unique
// across the whole history, which may be resumed by a new Provider or
// continued with another provider (Anthropic rejects repeated tool_use
// ids); a counter would start again at call_1.
func newCallID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Not expected on supported systems; time plus a counter still
		// differs between calls and between runs.
		return fmt.Sprintf("call_%x_%d", time.Now().UnixNano(), callSeq.Add(1))
	}
	return "call_" + hex.EncodeToString(b[:])
}

var callSeq atomic.Uint64

// modelName matches the model ids we are willing to put into the URL path.
var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// modelPath validates m and returns it without a "models/" prefix.
func modelPath(m string) (string, error) {
	m = strings.TrimPrefix(strings.TrimSpace(m), "models/")
	if !modelName.MatchString(m) {
		return "", fmt.Errorf("gemini: invalid model name %q", m)
	}
	return m, nil
}

// Stream performs one streamGenerateContent call.
func (p *Provider) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	emit := func(e llm.Event) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	model, err := modelPath(p.Model())
	if err != nil {
		return nil, err
	}
	body, err := p.buildRequest(req)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("gemini: encoding request: %v", err)
	}
	endpoint := p.baseURL + "/models/" + model + ":streamGenerateContent?alt=sse"
	build := func(ctx context.Context) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "text/event-stream")
		p.setKey(r)
		return r, nil
	}
	// llm.Do retries every 429, but a 429 for a used-up daily quota (or for
	// a model the key has no quota for at all) will not clear up within the
	// retry window: onRetry then stops the retries by cancelling doCtx, and
	// that error is returned at once.
	doCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var hopeless error
	onRetry := func(_ int, wait time.Duration, err error) {
		if quotaExhausted(err) {
			hopeless = err
			cancel()
			return
		}
		emit(llm.Event{Type: llm.EventInfo, Text: retryText(wait, err)})
	}
	resp, err := llm.Do(doCtx, p.client, p.label(), llm.RetryPolicy{}, build, errorMessage, onRetry, p.apiKey)
	if err != nil {
		if hopeless != nil && ctx.Err() == nil {
			return nil, hopeless
		}
		return nil, err
	}
	defer resp.Body.Close()
	// Closing the body is what unblocks a read that is waiting on the
	// network, so do it as soon as ctx is cancelled.
	stop := context.AfterFunc(ctx, func() { resp.Body.Close() })
	defer stop()

	a := newAssembler(emit, newCallID)
	err = llm.ReadSSE(resp.Body, func(ev llm.SSEEvent) error {
		return a.handle(p, ev.Data)
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var apiErr *llm.APIError
		if errors.As(err, &apiErr) {
			return nil, err
		}
		return nil, &llm.APIError{Provider: p.label(), Message: llm.Redact("reading stream: "+err.Error(), p.apiKey), Retryable: true}
	}
	return a.finish(p)
}

// setKey adds the API key header when a key is configured.
func (p *Provider) setKey(r *http.Request) {
	if p.apiKey != "" {
		r.Header.Set("x-goog-api-key", p.apiKey)
	}
}

// retryText describes a retry wait for the UI, e.g. "retrying in 4s (HTTP 503)".
func retryText(wait time.Duration, err error) string {
	if wait >= time.Second {
		wait = wait.Round(time.Second)
	} else {
		wait = wait.Round(time.Millisecond)
	}
	reason := "connection error"
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) && apiErr.Status != 0 {
		reason = "HTTP " + strconv.Itoa(apiErr.Status)
	}
	return fmt.Sprintf("retrying in %s (%s)", wait, reason)
}

// quotaExhausted reports whether err is a 429 that retrying will not fix:
// Google's message then names a per-day quota, or a quota of "limit: 0"
// (the model is not available on the key's plan).
func quotaExhausted(err error) bool {
	var apiErr *llm.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTooManyRequests {
		return false
	}
	msg := strings.ToLower(apiErr.Message)
	return strings.Contains(msg, "per day") || strings.Contains(msg, "limit: 0,")
}

// apiErrorBody is Google's error object: {"error": {"code", "message", "status"}}.
type apiErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func (e *apiErrorBody) text() string {
	switch {
	case e.Status != "" && e.Message != "":
		return e.Status + ": " + e.Message
	case e.Message != "":
		return e.Message
	default:
		return e.Status
	}
}

// errorMessage extracts the message from an error body. Google sends an
// object, or (for some streaming endpoints) an array holding one.
func errorMessage(body []byte) string {
	var obj struct {
		Error *apiErrorBody `json:"error"`
	}
	if json.Unmarshal(body, &obj) == nil && obj.Error != nil {
		return obj.Error.text()
	}
	var arr []struct {
		Error *apiErrorBody `json:"error"`
	}
	if json.Unmarshal(body, &arr) == nil && len(arr) > 0 && arr[0].Error != nil {
		return arr[0].Error.text()
	}
	return ""
}

// ListModels lists the models that support generateContent, sorted.
func (p *Provider) ListModels(ctx context.Context) ([]string, error) {
	var out []string
	token := ""
	// The API pages its answer; 10 pages of 1000 is far more than exists.
	for page := 0; page < 10; page++ {
		q := url.Values{"pageSize": {"1000"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		endpoint := p.baseURL + "/models?" + q.Encode()
		build := func(ctx context.Context) (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return nil, err
			}
			p.setKey(r)
			return r, nil
		}
		resp, err := llm.Do(ctx, p.client, p.label(), llm.RetryPolicy{MaxRetries: 2}, build, errorMessage, nil, p.apiKey)
		if err != nil {
			return nil, err
		}
		var list struct {
			Models []struct {
				Name                       string   `json:"name"`
				SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			NextPageToken string `json:"nextPageToken"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&list)
		resp.Body.Close()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%s: decoding model list: %v", p.label(), err)
		}
		for _, m := range list.Models {
			for _, method := range m.SupportedGenerationMethods {
				if method == "generateContent" {
					out = append(out, strings.TrimPrefix(m.Name, "models/"))
					break
				}
			}
		}
		token = list.NextPageToken
		if token == "" {
			break
		}
	}
	sort.Strings(out)
	return out, nil
}

// isLoopback reports whether host is localhost or a loopback IP, the only
// places an API key may travel over plain http.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
