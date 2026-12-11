package gemini

import (
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
)

func TestNewRefusesKeyOverPlainHTTP(t *testing.T) {
	_, err := New(llm.ProviderConfig{Name: "g", BaseURL: "http://example.com/v1beta", APIKey: "k-123456"})
	if err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Fatalf("want plain-http refusal, got %v", err)
	}
	if strings.Contains(err.Error(), "k-123456") {
		t.Fatal("key in error")
	}
	for _, base := range []string{"http://127.0.0.1:8080/v1beta", "http://localhost:9/v1beta", "http://[::1]:9/v1beta", "https://example.com/v1beta"} {
		if _, err := New(llm.ProviderConfig{Name: "g", BaseURL: base, APIKey: "k-123456"}); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
	if _, err := New(llm.ProviderConfig{Name: "g", BaseURL: "http://example.com/v1beta"}); err != nil {
		t.Errorf("no key over http should be allowed: %v", err)
	}
}
