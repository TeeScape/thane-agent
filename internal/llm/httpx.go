package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// NewHTTPClient returns the client adapters use by default. There is no
// overall timeout (responses stream for minutes); connection setup and
// response headers are bounded instead. Proxy settings come from the
// standard environment variables. Redirects are never followed (see
// NoRedirect).
func NewHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: refuseRedirect,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 5 * time.Minute,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          10,
		},
	}
}

// NewLocalHTTPClient is NewHTTPClient for a server the caller has checked
// to be on this machine (or one the user trusts): it never uses a proxy
// from the environment, which would carry the request elsewhere, and it
// has no response-header timeout (a local model on a CPU may take many
// minutes before its first byte).
func NewLocalHTTPClient() *http.Client {
	c := NewHTTPClient()
	t := c.Transport.(*http.Transport)
	t.Proxy = nil
	t.ResponseHeaderTimeout = 0
	dial := t.DialContext
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// "localhost" must really be this machine, whatever the
		// system's resolver says.
		if host, port, err := net.SplitHostPort(addr); err == nil && strings.EqualFold(host, "localhost") {
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !ip.IP.IsLoopback() {
					return nil, fmt.Errorf("localhost resolves to %s, which is not this machine", ip.IP)
				}
			}
			// Try each checked address (::1 and 127.0.0.1 often both).
			var lastErr error
			for _, ip := range ips {
				c, err := dial(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				if err == nil {
					return c, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("localhost does not resolve")
			}
			return nil, lastErr
		}
		return dial(ctx, network, addr)
	}
	return c
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NoRedirect returns a shallow copy of c (nil = NewHTTPClient()) that never
// follows redirects. Go strips Authorization on a redirect to another host
// but re-sends custom headers such as x-api-key and x-goog-api-key, and a
// redirect could also point thane at an internal host; LLM APIs never
// redirect, so every request thane makes refuses them. Do applies this to
// any client it is given; use it directly for requests that bypass Do.
func NoRedirect(c *http.Client) *http.Client {
	if c == nil {
		return NewHTTPClient()
	}
	cp := *c
	cp.CheckRedirect = refuseRedirect
	return &cp
}

// APIError is a non-2xx answer from a provider.
type APIError struct {
	Provider  string
	Status    int
	Message   string // provider's error message, already redacted
	Retryable bool
}

func (e *APIError) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("%s: %s", e.Provider, e.Message)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.Status, e.Message)
}

// IsRetryableStatus reports whether an HTTP status is worth retrying.
func IsRetryableStatus(code int) bool {
	return code == 408 || code == 409 || code == 429 || code >= 500
}

// Redact replaces every occurrence of each non-empty secret in s.
func Redact(s string, secrets ...string) string {
	for _, sec := range secrets {
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

// RetryPolicy controls Do.
type RetryPolicy struct {
	MaxRetries int           // retries after the first attempt; default 4
	BaseDelay  time.Duration // default 1s, doubled each attempt
	MaxDelay   time.Duration // default 30s
}

// Do sends the request built by build, retrying connection errors and
// retryable statuses with exponential backoff (honouring Retry-After).
// build is called once per attempt so bodies can be re-read. onRetry, when
// non-nil, is told about each wait. On a non-2xx final answer Do reads (up
// to 64 KiB of) the body, closes it and returns an *APIError whose message is
// extracted by errMsg (nil = raw body) and redacted with secrets. On success
// the caller owns resp.Body.
func Do(ctx context.Context, client *http.Client, provider string, policy RetryPolicy,
	build func(ctx context.Context) (*http.Request, error),
	errMsg func(body []byte) string,
	onRetry func(attempt int, wait time.Duration, err error),
	secrets ...string,
) (*http.Response, error) {
	client = NoRedirect(client)
	if policy.MaxRetries == 0 {
		policy.MaxRetries = 4
	}
	if policy.BaseDelay == 0 {
		policy.BaseDelay = time.Second
	}
	if policy.MaxDelay == 0 {
		policy.MaxDelay = 30 * time.Second
	}
	delay := policy.BaseDelay
	for attempt := 0; ; attempt++ {
		req, err := build(ctx)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		var lastErr error
		var wait time.Duration
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = &APIError{Provider: provider, Message: Redact(err.Error(), secrets...), Retryable: true}
		} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			msg := ""
			if errMsg != nil {
				msg = errMsg(body)
			}
			if msg == "" {
				msg = strings.TrimSpace(string(bytes.ToValidUTF8(body, nil)))
			}
			if msg == "" {
				msg = http.StatusText(resp.StatusCode)
			}
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				msg = "the server answered with a redirect, which thane never follows; check base_url"
			}
			apiErr := &APIError{Provider: provider, Status: resp.StatusCode,
				Message: Redact(msg, secrets...), Retryable: IsRetryableStatus(resp.StatusCode)}
			if !apiErr.Retryable {
				return nil, apiErr
			}
			lastErr = apiErr
			wait = retryAfter(resp.Header.Get("Retry-After"))
		}
		if attempt >= policy.MaxRetries {
			return nil, lastErr
		}
		if wait <= 0 || wait > policy.MaxDelay*4 {
			wait = delay
		}
		delay *= 2
		if delay > policy.MaxDelay {
			delay = policy.MaxDelay
		}
		if onRetry != nil {
			onRetry(attempt+1, wait, lastErr)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// IsCanceled reports whether err comes from a cancelled context.
func IsCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
