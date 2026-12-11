// Package config reads thane's configuration file and turns a provider entry
// into an llm.ProviderConfig, resolving its API key.
//
// Nothing in this package prints or logs an API key, and no error message
// or warning ever contains a key value.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
)

// Provider types understood by thane (the "type" field of a provider entry).
const (
	TypeOpenAI    = "openai"
	TypeAnthropic = "anthropic"
	TypeGemini    = "gemini"
	TypeOllama    = "ollama"
	TypeClaudeCLI = "claude-cli"
)

// Config is the whole configuration file.
type Config struct {
	DefaultProvider string                   `json:"default_provider"`
	Mode            core.Mode                `json:"mode"`
	MaxSteps        int                      `json:"max_steps"`
	BashTimeoutSec  int                      `json:"bash_timeout_sec"`
	ShowThinking    bool                     `json:"show_thinking"`
	Providers       map[string]ProviderEntry `json:"providers"`
}

// ProviderEntry is one entry of "providers". The key of the entry is the
// provider's name.
type ProviderEntry struct {
	Type    string `json:"type"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url,omitempty"`
	// Key sources, tried in this order: the environment variable named by
	// APIKeyEnv, the output of APIKeyCmd, the literal APIKey.
	APIKeyEnv     string            `json:"api_key_env,omitempty"`
	APIKeyCmd     []string          `json:"api_key_cmd,omitempty"`
	APIKey        Secret            `json:"api_key,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	ContextWindow int               `json:"context_window"`
	Extra         map[string]string `json:"extra,omitempty"`
}

// Secret is a string that fmt never prints: %v, %s, %+v and %#v all show
// "[REDACTED]", so printing a ProviderEntry or a Config cannot leak a key.
type Secret string

func (Secret) String() string   { return "[REDACTED]" }
func (Secret) GoString() string { return `"[REDACTED]"` }

// Hooks to the outside world. Tests replace them; production code never
// reassigns them.
var (
	getenv        = os.Getenv
	homeDir       = os.UserHomeDir
	lookPath      = exec.LookPath
	runKeyCmd     = runCommand // runs api_key_cmd; see keys.go
	keyCmdTimeout = 10 * time.Second
)

// maxFileSize bounds the config file we are willing to read.
const maxFileSize = 1 << 20

// maxBashTimeoutSec keeps bash_timeout_sec far from time.Duration overflow.
const maxBashTimeoutSec = 24 * 60 * 60

// Default returns the built-in configuration (a fresh copy every call).
func Default() *Config {
	return &Config{
		Mode:           core.ModeAsk,
		MaxSteps:       60,
		BashTimeoutSec: 120,
		Providers: map[string]ProviderEntry{
			"anthropic":   {Type: TypeAnthropic, Model: "claude-opus-5-5", APIKeyEnv: "ANTHROPIC_API_KEY", ContextWindow: 200000},
			"openai":      {Type: TypeOpenAI, Model: "", APIKeyEnv: "OPENAI_API_KEY", ContextWindow: 272000},
			"gemini":      {Type: TypeGemini, Model: "gemini-flash-latest", APIKeyEnv: "GEMINI_API_KEY", ContextWindow: 1000000},
			"ollama":      {Type: TypeOllama, Model: "", BaseURL: "http://127.0.0.1:11434", ContextWindow: 16384},
			"claude-code": {Type: TypeClaudeCLI, Model: "", ContextWindow: 200000},
		},
	}
}

// DefaultPath is $THANE_CONFIG, else $XDG_CONFIG_HOME/thane/config.json, else
// ~/.config/thane/config.json. It is "" when none of these can be determined
// (no home directory); Load("") returns the defaults.
func DefaultPath() string {
	if p := getenv("THANE_CONFIG"); p != "" {
		return p
	}
	if dir := xdgDir("XDG_CONFIG_HOME", ".config"); dir != "" {
		return filepath.Join(dir, "thane", "config.json")
	}
	return ""
}

// DataDir is where sessions and input history live: $XDG_DATA_HOME/thane,
// else ~/.local/share/thane ("" when there is no home directory). It is not
// created here.
func DataDir() string {
	if dir := xdgDir("XDG_DATA_HOME", filepath.Join(".local", "share")); dir != "" {
		return filepath.Join(dir, "thane")
	}
	return ""
}

// xdgDir returns $env when it is an absolute path (the XDG spec says
// relative values must be ignored), else ~/fallback.
func xdgDir(env, fallback string) string {
	if d := getenv(env); filepath.IsAbs(d) {
		return d
	}
	home, err := homeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, fallback)
}

// Load reads the config file at path and merges it over Default(). A
// missing file (or path == "") yields the defaults. Warnings are problems
// worth telling the user about that do not stop thane from running.
func Load(path string) (*Config, []string, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("config: %w", err)
	}
	defer f.Close()
	// Stat the open file (not the path) so the permission check below is
	// about the very file we read.
	st, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("config: %w", err)
	}
	if st.IsDir() {
		return nil, nil, fmt.Errorf("config %s: is a directory", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}
	if len(data) > maxFileSize {
		return nil, nil, fmt.Errorf("config %s: file is larger than %d bytes", path, maxFileSize)
	}
	if err := cfg.merge(data); err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}

	var warnings []string
	if perm := st.Mode().Perm(); perm&0o077 != 0 && runtime.GOOS != "windows" && cfg.hasLiteralKey() {
		warnings = append(warnings, fmt.Sprintf(
			"%s contains an api_key and is readable by other users (mode %04o); run: chmod 600 %s",
			path, perm, path))
	}
	warnings = append(warnings, cfg.plainHTTPWarnings()...)
	return cfg, warnings, nil
}

// WriteDefault writes Default() to path for the user to edit. It never
// overwrites an existing file (or follows a symlink there). The file is
// created 0600; missing parent directories are created 0700 (existing
// directories are left as they are).
func WriteDefault(path string) error {
	if path == "" {
		return errors.New("config: no config path (set $THANE_CONFIG or $HOME)")
	}
	data, err := json.MarshalIndent(Default(), "", "  ")
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// O_EXCL: fail if anything (file, symlink, dangling symlink) is there.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("config: %s already exists; not overwriting it", path)
	}
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("config: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

// ProviderNames lists the configured provider names, sorted.
func (c *Config) ProviderNames() []string {
	names := make([]string, 0, len(c.Providers))
	for n := range c.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// BashTimeout is bash_timeout_sec as a duration.
func (c *Config) BashTimeout() time.Duration {
	return time.Duration(c.BashTimeoutSec) * time.Second
}

// fileConfig mirrors Config as it appears in the file. Pointers tell
// "absent" apart from a zero value; provider entries stay raw so each one
// is decoded on its own and errors can name the provider.
type fileConfig struct {
	DefaultProvider *string                    `json:"default_provider"`
	Mode            *core.Mode                 `json:"mode"`
	MaxSteps        *int                       `json:"max_steps"`
	BashTimeoutSec  *int                       `json:"bash_timeout_sec"`
	ShowThinking    *bool                      `json:"show_thinking"`
	Providers       map[string]json.RawMessage `json:"providers"`
}

// merge applies a config file over c. Fields present in the file replace
// c's; a provider entry replaces the entry of the same name as a whole,
// and an entry whose value is null removes that provider.
func (c *Config) merge(data []byte) error {
	var f fileConfig
	if err := decodeStrict(data, &f); err != nil {
		return describe("", err, data)
	}
	if f.DefaultProvider != nil {
		c.DefaultProvider = *f.DefaultProvider
	}
	if f.Mode != nil {
		c.Mode = *f.Mode
	}
	if f.MaxSteps != nil {
		c.MaxSteps = *f.MaxSteps
	}
	if f.BashTimeoutSec != nil {
		c.BashTimeoutSec = *f.BashTimeoutSec
	}
	if f.ShowThinking != nil {
		c.ShowThinking = *f.ShowThinking
	}
	// Sorted so that, with several bad entries, the error is stable.
	names := make([]string, 0, len(f.Providers))
	for n := range f.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		raw := f.Providers[name]
		if string(bytes.TrimSpace(raw)) == "null" {
			delete(c.Providers, name)
			continue
		}
		var e ProviderEntry
		if err := decodeStrict(raw, &e); err != nil {
			return describe("providers."+name, err, raw)
		}
		c.Providers[name] = e
	}
	return nil
}

// decodeStrict decodes exactly one JSON value into v, rejecting unknown
// object fields and anything after the value.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON object")
	}
	return nil
}

// describe turns a decoding error into a message for a person editing the
// file. where is the dotted path of the value that was being decoded.
// Values from the file are never echoed (one of them could be a key).
func describe(where string, err error, data []byte) error {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		line, col := position(data, syn.Offset)
		return fmt.Errorf("invalid JSON at line %d, column %d: %s", line, col, strings.TrimPrefix(syn.Error(), "json: "))
	case errors.As(err, &typ):
		field := joinPath(where, typ.Field)
		// Value is e.g. "string" or "number 1.5": keep only the kind.
		got, _, _ := strings.Cut(typ.Value, " ")
		if field == "" {
			return fmt.Errorf("the file must contain a JSON object, not %s", article(got))
		}
		return fmt.Errorf("%s: expected %s, got %s", field, kindName(typ.Type), article(got))
	case errors.Is(err, io.EOF):
		return errors.New("the file is empty (expected a JSON object)")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("invalid JSON: unexpected end of file")
	}
	// Unknown fields and the like: the message already names the field.
	msg := strings.TrimPrefix(err.Error(), "json: ")
	if where != "" {
		msg = where + ": " + msg
	}
	return errors.New(msg)
}

// position converts a json.SyntaxError offset into the 1-based line and
// column of the offending byte. The offset counts the bytes read, so the
// offending byte is the last of them.
func position(data []byte, off int64) (line, col int) {
	off--
	if off > int64(len(data)) {
		off = int64(len(data))
	}
	if off < 0 {
		off = 0
	}
	before := data[:off]
	line = 1 + bytes.Count(before, []byte("\n"))
	col = int(off) - bytes.LastIndexByte(before, '\n')
	return line, col
}

func joinPath(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "." + b
}

// kindName names the JSON shape a Go type expects.
func kindName(t reflect.Type) string {
	if t == nil {
		return "another value"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return kindName(t.Elem())
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "a whole number"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		return "an array"
	case reflect.Map, reflect.Struct:
		return "an object"
	}
	return t.String()
}

func article(kind string) string {
	switch kind {
	case "":
		return "another value"
	case "array", "object":
		return "an " + kind
	case "bool":
		return "true/false"
	}
	return "a " + kind
}

// validate checks a merged config.
func (c *Config) validate() error {
	if _, err := core.ParseMode(string(c.Mode)); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	if c.MaxSteps < 1 {
		return errors.New("max_steps must be at least 1")
	}
	if c.BashTimeoutSec < 1 || c.BashTimeoutSec > maxBashTimeoutSec {
		return fmt.Errorf("bash_timeout_sec must be between 1 and %d", maxBashTimeoutSec)
	}
	for _, name := range c.ProviderNames() {
		if err := validateEntry(name, c.Providers[name]); err != nil {
			return err
		}
	}
	if c.DefaultProvider != "" {
		if _, ok := c.Providers[c.DefaultProvider]; !ok {
			return fmt.Errorf("default_provider %q is not a configured provider (have: %s)",
				c.DefaultProvider, strings.Join(c.ProviderNames(), ", "))
		}
	}
	return nil
}

// validateEntry checks one provider entry. Error messages never include
// base_url (it may carry credentials) or any key source.
func validateEntry(name string, e ProviderEntry) error {
	if !validName(name) {
		return fmt.Errorf("providers: invalid provider name %q (use letters, digits, '.', '_' or '-', at most 64)", name)
	}
	p := "providers." + name
	switch e.Type {
	case TypeOpenAI, TypeAnthropic, TypeGemini, TypeOllama, TypeClaudeCLI:
	case "":
		return fmt.Errorf("%s.type is required (openai, anthropic, gemini, ollama or claude-cli)", p)
	default:
		return fmt.Errorf("%s.type: unknown type %q (want openai, anthropic, gemini, ollama or claude-cli)", p, e.Type)
	}
	if e.BaseURL != "" {
		u, err := url.Parse(e.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%s.base_url must be an http:// or https:// URL", p)
		}
	}
	if len(e.APIKeyCmd) > 0 && strings.TrimSpace(e.APIKeyCmd[0]) == "" {
		return fmt.Errorf("%s.api_key_cmd: the first element must name the program to run", p)
	}
	if e.MaxTokens < 0 {
		return fmt.Errorf("%s.max_tokens must not be negative", p)
	}
	if e.ContextWindow < 0 {
		return fmt.Errorf("%s.context_window must not be negative", p)
	}
	return nil
}

// validName accepts [A-Za-z0-9][A-Za-z0-9._-]{0,63}: names are typed on
// the command line and shown in the terminal.
func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// hasLiteralKey reports whether any entry carries an inline api_key.
func (c *Config) hasLiteralKey() bool {
	for _, e := range c.Providers {
		if e.APIKey != "" {
			return true
		}
	}
	return false
}

// plainHTTPWarnings flags entries that would send a key over unencrypted
// http to another machine, where anyone on the network path can read it.
func (c *Config) plainHTTPWarnings() []string {
	var out []string
	for _, name := range c.ProviderNames() {
		e := c.Providers[name]
		if e.Type == TypeClaudeCLI || e.BaseURL == "" || !keySourceAvailable(e) {
			continue
		}
		u, err := url.Parse(e.BaseURL)
		if err != nil || u.Scheme != "http" || isLoopback(u.Hostname()) {
			continue
		}
		out = append(out, fmt.Sprintf(
			"provider %q sends its API key over unencrypted http to %s; use https", name, u.Host))
	}
	return out
}

func isLoopback(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
