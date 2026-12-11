package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// stubCmd replaces api_key_cmd execution, recording each argv it gets.
func stubCmd(t *testing.T, out string, err error) *[][]string {
	t.Helper()
	var calls [][]string
	old := runKeyCmd
	runKeyCmd = func(argv []string, timeout time.Duration) (string, error) {
		if timeout != 10*time.Second {
			t.Errorf("api_key_cmd timeout = %v, want 10s", timeout)
		}
		calls = append(calls, append([]string(nil), argv...))
		return out, err
	}
	t.Cleanup(func() { runKeyCmd = old })
	return &calls
}

func stubLookPath(t *testing.T, found ...string) {
	t.Helper()
	old := lookPath
	lookPath = func(name string) (string, error) {
		for _, f := range found {
			if f == name {
				return "/usr/local/bin/" + name, nil
			}
		}
		return "", errors.New("not found")
	}
	t.Cleanup(func() { lookPath = old })
}

func cfgWith(entries map[string]ProviderEntry) *Config {
	c := Default()
	c.Providers = entries
	return c
}

func TestResolveKeyOrder(t *testing.T) {
	cmdArgv := []string{"security", "find-generic-password", "-s", "thane-x", "-w"}
	entry := ProviderEntry{Type: TypeAnthropic, APIKeyEnv: "X_KEY", APIKeyCmd: cmdArgv, APIKey: "key-from-literal"}
	c := cfgWith(map[string]ProviderEntry{"x": entry})

	// 1. The environment variable wins; the command is not run.
	stubEnv(t, map[string]string{"X_KEY": "  key-from-env\n"})
	calls := stubCmd(t, "key-from-cmd\n", nil)
	pc, err := c.Resolve("x")
	if err != nil || pc.APIKey != "key-from-env" {
		t.Fatalf("env: key=%q err=%v", pc.APIKey, err)
	}
	if len(*calls) != 0 {
		t.Errorf("api_key_cmd ran although the env var was set")
	}

	// 2. No env var: the command's output, trimmed.
	stubEnv(t, map[string]string{"X_KEY": "   "})
	pc, err = c.Resolve("x")
	if err != nil || pc.APIKey != "key-from-cmd" {
		t.Fatalf("cmd: key=%q err=%v", pc.APIKey, err)
	}
	if len(*calls) != 1 || !reflect.DeepEqual((*calls)[0], cmdArgv) {
		t.Errorf("api_key_cmd calls = %q, want [%q]", *calls, cmdArgv)
	}

	// 3. No env var, no command: the literal.
	entry.APIKeyCmd = nil
	c.Providers["x"] = entry
	pc, err = c.Resolve("x")
	if err != nil || pc.APIKey != "key-from-literal" {
		t.Fatalf("literal: key=%q err=%v", pc.APIKey, err)
	}
}

func TestResolveCmdFailureIsAnError(t *testing.T) {
	stubEnv(t, nil)
	c := cfgWith(map[string]ProviderEntry{
		"x": {Type: TypeOpenAI, APIKeyCmd: []string{"pass", "thane"}, APIKey: "literal-fallback-key"},
	})
	stubCmd(t, "", errors.New("pass failed (exit status 1)"))
	_, err := c.Resolve("x")
	if err == nil || !strings.Contains(err.Error(), "api_key_cmd") || strings.Contains(err.Error(), "literal-fallback-key") {
		t.Errorf("err = %v, want an api_key_cmd error without the key", err)
	}
	stubCmd(t, " \n", nil)
	if _, err := c.Resolve("x"); err == nil || !strings.Contains(err.Error(), "printed no key") {
		t.Errorf("empty output: err = %v", err)
	}
}

func TestResolveGeminiGoogleFallback(t *testing.T) {
	c := Default()
	stubEnv(t, map[string]string{"GOOGLE_API_KEY": "key-google"})
	pc, err := c.Resolve("gemini")
	if err != nil || pc.APIKey != "key-google" {
		t.Fatalf("key=%q err=%v", pc.APIKey, err)
	}
	stubEnv(t, map[string]string{"GOOGLE_API_KEY": "key-google", "GEMINI_API_KEY": "key-gemini"})
	if pc, _ := c.Resolve("gemini"); pc.APIKey != "key-gemini" {
		t.Errorf("GEMINI_API_KEY should win, got %q", pc.APIKey)
	}
	// GOOGLE_API_KEY is only for gemini.
	stubEnv(t, map[string]string{"GOOGLE_API_KEY": "key-google"})
	if _, err := c.Resolve("anthropic"); err == nil {
		t.Error("anthropic used GOOGLE_API_KEY")
	}
}

func TestResolveMissingKey(t *testing.T) {
	stubEnv(t, nil)
	stubCmd(t, "", errors.New("must not run"))
	c := Default()
	c.Providers["openai-explicit"] = ProviderEntry{Type: TypeOpenAI, BaseURL: "https://API.openai.com/v1/", APIKeyEnv: "OPENAI_API_KEY"}
	c.Providers["lmstudio"] = ProviderEntry{Type: TypeOpenAI, BaseURL: "http://127.0.0.1:1234/v1", APIKeyEnv: "LM_KEY"}
	c.Providers["nokeyenv"] = ProviderEntry{Type: TypeAnthropic}

	required := map[string]string{
		"anthropic":       "$ANTHROPIC_API_KEY",
		"gemini":          "$GEMINI_API_KEY",
		"openai":          "$OPENAI_API_KEY",
		"openai-explicit": "$OPENAI_API_KEY",
		"nokeyenv":        "api_key_cmd",
	}
	for name, hint := range required {
		_, err := c.Resolve(name)
		if err == nil {
			t.Errorf("%s: missing key accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "needs an API key") || !strings.Contains(err.Error(), hint) {
			t.Errorf("%s: err = %v, want a hint naming %s", name, err, hint)
		}
	}
	if _, err := c.Resolve("gemini"); err == nil || !strings.Contains(err.Error(), "GOOGLE_API_KEY") {
		t.Errorf("gemini hint should mention GOOGLE_API_KEY: %v", err)
	}
	for _, name := range []string{"lmstudio", "ollama", "claude-code"} {
		pc, err := c.Resolve(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if pc.APIKey != "" {
			t.Errorf("%s: unexpected key", name)
		}
	}
}

func TestResolveClaudeCLIIgnoresKeySources(t *testing.T) {
	stubEnv(t, map[string]string{"X": "some-key"})
	calls := stubCmd(t, "k", nil)
	c := cfgWith(map[string]ProviderEntry{"cc": {Type: TypeClaudeCLI, APIKeyEnv: "X", APIKeyCmd: []string{"x"}}})
	pc, err := c.Resolve("cc")
	if err != nil || pc.APIKey != "" || len(*calls) != 0 {
		t.Errorf("claude-cli: key=%q err=%v cmd calls=%d", pc.APIKey, err, len(*calls))
	}
}

func TestResolveRejectsControlCharacters(t *testing.T) {
	const secret = "sk-line-one"
	stubEnv(t, map[string]string{"K": secret + "\nsk-line-two"})
	c := cfgWith(map[string]ProviderEntry{"x": {Type: TypeAnthropic, APIKeyEnv: "K"}})
	_, err := c.Resolve("x")
	if err == nil || !strings.Contains(err.Error(), "control characters") || !strings.Contains(err.Error(), "$K") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "sk-line") {
		t.Errorf("error contains the key: %v", err)
	}
}

func TestResolveFields(t *testing.T) {
	stubEnv(t, map[string]string{"OR_KEY": "key-or"})
	c := cfgWith(map[string]ProviderEntry{"or": {
		Type: TypeOpenAI, Model: "m1", BaseURL: "https://openrouter.ai/api/v1/", APIKeyEnv: "OR_KEY",
		MaxTokens: 4096, ContextWindow: 128000, Extra: map[string]string{"reasoning_effort": "low"},
	}})
	pc, err := c.Resolve("or")
	if err != nil {
		t.Fatal(err)
	}
	if pc.Name != "or" || pc.Type != TypeOpenAI || pc.Model != "m1" || pc.BaseURL != "https://openrouter.ai/api/v1" ||
		pc.APIKey != "key-or" || pc.MaxTokens != 4096 || pc.ContextWindow != 128000 || pc.Extra["reasoning_effort"] != "low" {
		t.Errorf("unexpected ProviderConfig (key hidden): name=%s type=%s model=%s base=%s max=%d ctx=%d extra=%v",
			pc.Name, pc.Type, pc.Model, pc.BaseURL, pc.MaxTokens, pc.ContextWindow, pc.Extra)
	}
	// Extra is a copy.
	pc.Extra["reasoning_effort"] = "high"
	if c.Providers["or"].Extra["reasoning_effort"] != "low" {
		t.Error("Resolve shares Extra with the config")
	}
}

func TestResolveUnknownAndInvalid(t *testing.T) {
	stubEnv(t, nil)
	c := Default()
	if _, err := c.Resolve("deepseek"); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Errorf("unknown provider: %v", err)
	}
	c.Providers["bad"] = ProviderEntry{Type: "nope"}
	if _, err := c.Resolve("bad"); err == nil {
		t.Error("invalid entry resolved")
	}
}

func TestPickDefault(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		bins    []string
		edit    func(c *Config)
		want    string
		wantErr string
	}{
		{name: "default_provider wins", env: map[string]string{"ANTHROPIC_API_KEY": "k"},
			edit: func(c *Config) { c.DefaultProvider = "gemini" }, want: "gemini"},
		{name: "unknown default_provider",
			edit: func(c *Config) { c.DefaultProvider = "nope" }, wantErr: "nope"},
		{name: "anthropic first", env: map[string]string{"ANTHROPIC_API_KEY": "k", "OPENAI_API_KEY": "k", "GEMINI_API_KEY": "k"},
			bins: []string{"claude"}, want: "anthropic"},
		{name: "then openai", env: map[string]string{"OPENAI_API_KEY": "k", "GEMINI_API_KEY": "k"}, want: "openai"},
		{name: "then gemini", env: map[string]string{"GEMINI_API_KEY": "k"}, bins: []string{"claude"}, want: "gemini"},
		{name: "gemini via GOOGLE_API_KEY", env: map[string]string{"GOOGLE_API_KEY": "k"}, want: "gemini"},
		{name: "then claude-code", bins: []string{"claude"}, want: "claude-code"},
		{name: "custom claude_bin", bins: []string{"/opt/claude"}, want: "claude-code",
			edit: func(c *Config) {
				e := c.Providers["claude-code"]
				e.Extra = map[string]string{"claude_bin": "/opt/claude"}
				c.Providers["claude-code"] = e
			}},
		{name: "then ollama", want: "ollama"},
		{name: "api_key_cmd counts without running", want: "anthropic",
			edit: func(c *Config) {
				e := c.Providers["anthropic"]
				e.APIKeyCmd = []string{"security", "find-generic-password", "-w"}
				c.Providers["anthropic"] = e
			}},
		{name: "literal key counts", want: "openai",
			edit: func(c *Config) {
				e := c.Providers["openai"]
				e.APIKey = "k"
				c.Providers["openai"] = e
			}},
		{name: "openai at a local base_url needs no key", want: "openai",
			edit: func(c *Config) {
				c.Providers["openai"] = ProviderEntry{Type: TypeOpenAI, BaseURL: "http://localhost:8080/v1"}
			}},
		{name: "nothing usable", wantErr: "no usable provider",
			edit: func(c *Config) { delete(c.Providers, "ollama") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubEnv(t, tt.env)
			stubLookPath(t, tt.bins...)
			calls := stubCmd(t, "", errors.New("must not run"))
			c := Default()
			if tt.edit != nil {
				tt.edit(c)
			}
			got, err := c.PickDefault()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("PickDefault = %q, %v; want %q", got, err, tt.want)
			}
			if len(*calls) != 0 {
				t.Errorf("PickDefault ran api_key_cmd")
			}
		})
	}
}

// The tests below run real processes through runCommand.

func skipIfNoUnixTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh, echo, sleep, pwd")
	}
}

func TestRunCommandNoShell(t *testing.T) {
	skipIfNoUnixTools(t)
	// A shell would expand $HOME, run the second command and glob *.
	out, err := runCommand([]string{"echo", "$HOME;", "echo", "pwned", "*"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(out), "$HOME; echo pwned *"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestRunCommandRunsInHomeDir(t *testing.T) {
	skipIfNoUnixTools(t)
	home := t.TempDir()
	stubHome(t, home)
	out, err := runCommand([]string{"pwd", "-P"}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(home)
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("working dir = %q, want %q", got, want)
	}
}

func TestRunCommandTimeout(t *testing.T) {
	skipIfNoUnixTools(t)
	start := time.Now()
	_, err := runCommand([]string{"sleep", "10"}, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("err = %v, want a timeout", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v, the timeout did not stop the command", d)
	}
	// A child that keeps stdout open does not hold us past WaitDelay.
	start = time.Now()
	_, err = runCommand([]string{"sh", "-c", "sleep 10 & sleep 10"}, 200*time.Millisecond)
	if err == nil {
		t.Error("expected an error")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v with a lingering child", d)
	}
}

func TestRunCommandDoesNotLeakOutput(t *testing.T) {
	skipIfNoUnixTools(t)
	_, err := runCommand([]string{"sh", "-c", "echo STDERR-SECRET-123 >&2; echo STDOUT-SECRET-456; exit 3"}, 5*time.Second)
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	if strings.Contains(msg, "SECRET") {
		t.Errorf("error leaks command output: %q", msg)
	}
	if !strings.Contains(msg, "exit status 3") || !strings.Contains(msg, "sh") {
		t.Errorf("error should name the program and status: %q", msg)
	}
	// The same holds through Resolve with the real runner.
	stubEnv(t, nil)
	old := runKeyCmd
	runKeyCmd = runCommand
	t.Cleanup(func() { runKeyCmd = old })
	c := cfgWith(map[string]ProviderEntry{"x": {Type: TypeAnthropic,
		APIKeyCmd: []string{"sh", "-c", "echo STDERR-SECRET-123 >&2; echo STDOUT-SECRET-456; exit 3"}}})
	if _, err := c.Resolve("x"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("Resolve err = %v", err)
	}
}

func TestRunCommandErrors(t *testing.T) {
	skipIfNoUnixTools(t)
	if _, err := runCommand(nil, time.Second); err == nil {
		t.Error("empty argv accepted")
	}
	if _, err := runCommand([]string{"thane-no-such-program-xyz"}, time.Second); err == nil || !strings.Contains(err.Error(), "cannot run") {
		t.Errorf("missing program: %v", err)
	}
	_, err := runCommand([]string{"sh", "-c", "head -c 200000 /dev/zero"}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("oversized output: %v", err)
	}
	// A script file run directly (argv[0] is a path).
	script := filepath.Join(t.TempDir(), "key.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'key-from-script\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Generous timeout: macOS may scan a newly written executable before
	// its first run, which can take seconds when the machine is busy.
	out, err := runCommand([]string{script}, 30*time.Second)
	if err != nil || out != "key-from-script\n" {
		t.Errorf("script: out=%q err=%v", out, err)
	}
}
