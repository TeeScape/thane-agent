package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDoRefusesRedirect(t *testing.T) {
	var hit atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		if r.Header.Get("x-api-key") != "" {
			t.Errorf("key header followed the redirect")
		}
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	for _, c := range []*http.Client{nil, srv.Client(), NewHTTPClient()} {
		_, err := Do(context.Background(), c, "test", RetryPolicy{MaxRetries: 1},
			func(ctx context.Context) (*http.Request, error) {
				req, err := http.NewRequestWithContext(ctx, "POST", srv.URL, strings.NewReader("{}"))
				if err == nil {
					req.Header.Set("x-api-key", "sk-secret-value")
				}
				return req, err
			}, nil, nil, "sk-secret-value")
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != http.StatusTemporaryRedirect || ae.Retryable {
			t.Fatalf("want non-retryable 307 APIError, got %v", err)
		}
		if strings.Contains(err.Error(), "sk-secret-value") {
			t.Fatalf("key leaked in error: %v", err)
		}
	}
	if hit.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", hit.Load())
	}
}

func TestNoRedirectCopies(t *testing.T) {
	c := &http.Client{}
	n := NoRedirect(c)
	if c.CheckRedirect != nil || n == c || n.CheckRedirect == nil {
		t.Fatal("NoRedirect must copy, not mutate")
	}
}

func TestRedact(t *testing.T) {
	if got := Redact("key=abcd1234 x", "abcd1234", "", "ab"); got != "key=[REDACTED] x" {
		t.Fatalf("got %q", got)
	}
}
