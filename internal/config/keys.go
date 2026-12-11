package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// maxKeyOutput bounds what api_key_cmd may print.
const maxKeyOutput = 64 << 10

// Resolve builds the adapter configuration for the named provider,
// resolving its API key: the environment variable named by api_key_env,
// then the output of api_key_cmd, then the literal api_key; for gemini,
// $GOOGLE_API_KEY is a last resort (so anything configured explicitly
// wins). A missing key is an error for anthropic, gemini, and openai at
// the official endpoint; local servers usually need none. claude-cli
// entries never resolve a key (the claude binary has its own login).
func (c *Config) Resolve(name string) (llm.ProviderConfig, error) {
	e, ok := c.Providers[name]
	if !ok {
		return llm.ProviderConfig{}, fmt.Errorf("unknown provider %q (configured: %s)",
			name, strings.Join(c.ProviderNames(), ", "))
	}
	if err := validateEntry(name, e); err != nil {
		return llm.ProviderConfig{}, err
	}
	pc := llm.ProviderConfig{
		Name:          name,
		Type:          e.Type,
		Model:         e.Model,
		BaseURL:       strings.TrimRight(e.BaseURL, "/"),
		MaxTokens:     e.MaxTokens,
		ContextWindow: e.ContextWindow,
	}
	if len(e.Extra) > 0 {
		pc.Extra = make(map[string]string, len(e.Extra))
		for k, v := range e.Extra {
			pc.Extra[k] = v
		}
	}
	if e.Type == TypeClaudeCLI {
		return pc, nil
	}
	key, err := resolveKey(name, e)
	if err != nil {
		return llm.ProviderConfig{}, err
	}
	if key == "" && keyRequired(e) {
		return llm.ProviderConfig{}, missingKeyError(name, e)
	}
	pc.APIKey = key
	return pc, nil
}

// resolveKey returns the key from the first source that yields one, or ""
// when no source does. A configured api_key_cmd that fails is an error
// rather than a silent fall-through.
func resolveKey(name string, e ProviderEntry) (string, error) {
	if e.APIKeyEnv != "" {
		if v := strings.TrimSpace(getenv(e.APIKeyEnv)); v != "" {
			return checkKey(name, v, "$"+e.APIKeyEnv)
		}
	}
	if len(e.APIKeyCmd) > 0 {
		out, err := runKeyCmd(e.APIKeyCmd, keyCmdTimeout)
		if err != nil {
			return "", fmt.Errorf("provider %q: api_key_cmd: %w", name, err)
		}
		v := strings.TrimSpace(out)
		if v == "" {
			return "", fmt.Errorf("provider %q: api_key_cmd printed no key", name)
		}
		return checkKey(name, v, "api_key_cmd")
	}
	if v := strings.TrimSpace(string(e.APIKey)); v != "" {
		return checkKey(name, v, "api_key")
	}
	if e.Type == TypeGemini {
		if v := strings.TrimSpace(getenv("GOOGLE_API_KEY")); v != "" {
			return checkKey(name, v, "$GOOGLE_API_KEY")
		}
	}
	return "", nil
}

// checkKey rejects keys with control characters (a stray newline from a
// file or command would otherwise end up in an HTTP header). source names
// where the key came from; the key itself is never part of the error.
func checkKey(name, key, source string) (string, error) {
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("provider %q: the API key from %s contains control characters (more than one line?)", name, source)
		}
	}
	return key, nil
}

// keyRequired reports whether e cannot work without a key: hosted APIs do,
// local servers (ollama, OpenAI-compatible at a custom base_url) usually
// do not.
func keyRequired(e ProviderEntry) bool {
	switch e.Type {
	case TypeAnthropic, TypeGemini:
		return true
	case TypeOpenAI:
		if e.BaseURL == "" {
			return true
		}
		u, err := url.Parse(e.BaseURL)
		return err != nil || strings.EqualFold(u.Hostname(), "api.openai.com")
	}
	return false
}

func missingKeyError(name string, e ProviderEntry) error {
	var how []string
	if e.APIKeyEnv != "" {
		how = append(how, "set $"+e.APIKeyEnv)
	}
	if e.Type == TypeGemini && e.APIKeyEnv != "GOOGLE_API_KEY" {
		how = append(how, "set $GOOGLE_API_KEY")
	}
	how = append(how, `add "api_key_cmd" (e.g. a keychain lookup) to its entry in the config file`)
	return fmt.Errorf("provider %q needs an API key: %s", name, strings.Join(how, ", or "))
}

// keySourceAvailable reports, without running anything, whether a key
// source looks present: a non-empty env var, a configured command, a
// literal key, or (gemini) $GOOGLE_API_KEY.
func keySourceAvailable(e ProviderEntry) bool {
	switch {
	case e.APIKeyEnv != "" && strings.TrimSpace(getenv(e.APIKeyEnv)) != "":
		return true
	case len(e.APIKeyCmd) > 0, e.APIKey != "":
		return true
	case e.Type == TypeGemini && strings.TrimSpace(getenv("GOOGLE_API_KEY")) != "":
		return true
	}
	return false
}

// PickDefault chooses the provider to start with: default_provider when
// set; otherwise the first usable of anthropic, openai, gemini (a key
// source is present), claude-code (the claude binary is on PATH), ollama.
//
// It never runs api_key_cmd: a configured command counts as usable, and if
// it then fails, Resolve reports why instead of thane silently sending the
// user's code to a different provider than the one they set up.
func (c *Config) PickDefault() (string, error) {
	if c.DefaultProvider != "" {
		if _, ok := c.Providers[c.DefaultProvider]; !ok {
			return "", fmt.Errorf("default_provider %q is not a configured provider (have: %s)",
				c.DefaultProvider, strings.Join(c.ProviderNames(), ", "))
		}
		return c.DefaultProvider, nil
	}
	for _, name := range []string{"anthropic", "openai", "gemini", "claude-code", "ollama"} {
		if e, ok := c.Providers[name]; ok && usable(e) {
			return name, nil
		}
	}
	return "", errors.New("no usable provider: set an API key (e.g. $ANTHROPIC_API_KEY, $OPENAI_API_KEY, $GEMINI_API_KEY), " +
		`install Claude Code, or set "default_provider" in the config file`)
}

// usable is PickDefault's side-effect-free readiness check.
func usable(e ProviderEntry) bool {
	switch e.Type {
	case TypeClaudeCLI:
		bin := e.Extra["claude_bin"]
		if bin == "" {
			bin = "claude"
		}
		_, err := lookPath(bin)
		return err == nil
	case TypeOllama:
		return true // local; whether it is running is checked on first use
	}
	return !keyRequired(e) || keySourceAvailable(e)
}

// runCommand runs argv directly: no shell, so nothing in argv is expanded,
// globbed or split. stdin and stderr are /dev/null, stdout is capped, the
// working directory is the home directory (not the possibly untrusted
// workspace), and the process is killed after timeout. Errors name the
// program and how it ended but never include anything it printed, since
// that might be the key.
func runCommand(argv []string, timeout time.Duration) (string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", errors.New("empty command")
	}
	prog := filepath.Base(argv[0])
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// exec.Command never uses a shell. A bare program name is looked up
	// in $PATH; os/exec refuses matches relative to the current directory.
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if home, err := homeDir(); err == nil && home != "" {
		cmd.Dir = home
	}
	out := &capWriter{max: maxKeyOutput}
	cmd.Stdout = out
	// cmd.Stdin and cmd.Stderr stay nil, which os/exec connects to
	// /dev/null: stderr is discarded so it cannot reach an error message.
	// If the program leaves children holding stdout open after being
	// killed, stop waiting for them after a second.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("%s timed out after %s", prog, timeout)
	case err != nil:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// ProcessState.String is just "exit status N" or "signal: X".
			return "", fmt.Errorf("%s failed (%s)", prog, exitErr.ProcessState.String())
		}
		// Start errors (not found, not executable) mention only the program path.
		return "", fmt.Errorf("cannot run %s: %v", prog, err)
	case out.overflow:
		return "", fmt.Errorf("%s printed more than %d bytes", prog, maxKeyOutput)
	}
	return out.buf.String(), nil
}

// capWriter keeps the first max bytes and silently drops the rest (always
// reporting success so the child is not killed by a broken pipe).
type capWriter struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	n := len(p)
	if room := w.max - w.buf.Len(); len(p) > room {
		w.overflow = true
		p = p[:max(room, 0)]
	}
	w.buf.Write(p)
	return n, nil
}
