package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
)

// TestMain makes every test hermetic: no test reads the real environment,
// finds real binaries or runs a real api_key_cmd unless it installs its
// own stub (the runCommand tests call runCommand directly).
func TestMain(m *testing.M) {
	getenv = func(string) string { return "" }
	homeDir = func() (string, error) { return "", errors.New("no home in tests") }
	lookPath = func(string) (string, error) { return "", errors.New("not found") }
	runKeyCmd = func([]string, time.Duration) (string, error) {
		return "", errors.New("api_key_cmd must be stubbed in tests")
	}
	os.Exit(m.Run())
}

// stubEnv replaces the environment for one test.
func stubEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	old := getenv
	getenv = func(k string) string { return vars[k] }
	t.Cleanup(func() { getenv = old })
}

func stubHome(t *testing.T, home string) {
	t.Helper()
	old := homeDir
	homeDir = func() (string, error) {
		if home == "" {
			return "", errors.New("no home")
		}
		return home, nil
	}
	t.Cleanup(func() { homeDir = old })
}

// writeConfig writes content to a fresh config file with the given mode.
func writeConfig(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // umask may have narrowed it
		t.Fatal(err)
	}
	return path
}

func mustLoad(t *testing.T, content string) (*Config, []string) {
	t.Helper()
	cfg, warns, err := Load(writeConfig(t, content, 0o600))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg, warns
}

func loadErr(t *testing.T, content string) error {
	t.Helper()
	_, _, err := Load(writeConfig(t, content, 0o600))
	if err == nil {
		t.Fatalf("Load(%s): expected an error", content)
	}
	return err
}

func TestDefault(t *testing.T) {
	c := Default()
	if c.Mode != core.ModeAsk || c.MaxSteps != 60 || c.BashTimeoutSec != 120 || c.ShowThinking || c.DefaultProvider != "" {
		t.Errorf("unexpected top-level defaults: %+v", c)
	}
	if got, want := c.BashTimeout(), 120*time.Second; got != want {
		t.Errorf("BashTimeout = %v, want %v", got, want)
	}
	want := []string{"anthropic", "claude-code", "gemini", "ollama", "openai"}
	if got := c.ProviderNames(); !reflect.DeepEqual(got, want) {
		t.Errorf("ProviderNames = %v, want %v", got, want)
	}
	checks := map[string]ProviderEntry{
		"anthropic":   {Type: TypeAnthropic, Model: "claude-opus-5-5", APIKeyEnv: "ANTHROPIC_API_KEY", ContextWindow: 200000},
		"openai":      {Type: TypeOpenAI, APIKeyEnv: "OPENAI_API_KEY", ContextWindow: 272000},
		"gemini":      {Type: TypeGemini, Model: "gemini-flash-latest", APIKeyEnv: "GEMINI_API_KEY", ContextWindow: 1000000},
		"ollama":      {Type: TypeOllama, BaseURL: "http://127.0.0.1:11434", ContextWindow: 16384},
		"claude-code": {Type: TypeClaudeCLI, ContextWindow: 200000},
	}
	for name, w := range checks {
		if got := c.Providers[name]; !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %+v, want %+v", name, got, w)
		}
	}
	if err := c.validate(); err != nil {
		t.Errorf("defaults do not validate: %v", err)
	}
	// Each call returns an independent copy.
	c.Providers["openai"] = ProviderEntry{Type: TypeOpenAI, Model: "changed"}
	if Default().Providers["openai"].Model != "" {
		t.Error("Default shares state between calls")
	}
}

func TestLoadMissingFile(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "nope", "config.json")} {
		cfg, warns, err := Load(path)
		if err != nil || len(warns) != 0 {
			t.Fatalf("Load(%q) = %v, %v", path, warns, err)
		}
		if !reflect.DeepEqual(cfg, Default()) {
			t.Errorf("Load(%q) is not Default()", path)
		}
	}
}

func TestLoadMergesOverDefaults(t *testing.T) {
	cfg, warns := mustLoad(t, `{
		"mode": "auto-edit",
		"max_steps": 10,
		"show_thinking": true,
		"providers": {
			"openai": {"type": "openai", "model": "gpt-x", "base_url": "http://localhost:1234/v1/", "context_window": 8000},
			"openrouter": {"type": "openai", "model": "m", "base_url": "https://openrouter.ai/api/v1",
				"api_key_env": "OPENROUTER_API_KEY", "extra": {"reasoning_effort": "high"}},
			"claude-code": null
		}
	}`)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
	if cfg.Mode != core.ModeAutoEdit || cfg.MaxSteps != 10 || !cfg.ShowThinking {
		t.Errorf("top-level fields not merged: %+v", cfg)
	}
	if cfg.BashTimeoutSec != 120 || cfg.DefaultProvider != "" {
		t.Errorf("absent fields lost their defaults: %+v", cfg)
	}
	// The user's entry replaces the default one as a whole: no api_key_env
	// is inherited from the default openai entry.
	if got, want := cfg.Providers["openai"], (ProviderEntry{Type: TypeOpenAI, Model: "gpt-x",
		BaseURL: "http://localhost:1234/v1/", ContextWindow: 8000}); !reflect.DeepEqual(got, want) {
		t.Errorf("openai = %+v, want %+v", got, want)
	}
	if cfg.Providers["openrouter"].Extra["reasoning_effort"] != "high" {
		t.Errorf("openrouter not added: %+v", cfg.Providers["openrouter"])
	}
	if _, ok := cfg.Providers["claude-code"]; ok {
		t.Error("null entry did not remove claude-code")
	}
	if !reflect.DeepEqual(cfg.Providers["anthropic"], Default().Providers["anthropic"]) {
		t.Error("untouched default entry changed")
	}
}

func TestLoadUnknownFieldNamesTheField(t *testing.T) {
	err := loadErr(t, `{"mode": "ask", "max_stepz": 3}`)
	if !strings.Contains(err.Error(), `"max_stepz"`) {
		t.Errorf("error does not name the field: %v", err)
	}
	err = loadErr(t, `{"providers": {"openai": {"type": "openai", "api_kye_env": "X"}}}`)
	if !strings.Contains(err.Error(), `"api_kye_env"`) || !strings.Contains(err.Error(), "providers.openai") {
		t.Errorf("error does not name the field and provider: %v", err)
	}
}

func TestLoadInvalidType(t *testing.T) {
	tests := []struct{ json, want string }{
		{`{"max_steps": "ten"}`, "max_steps: expected a whole number, got a string"},
		{`{"show_thinking": "yes"}`, "show_thinking: expected true or false"},
		{`{"providers": []}`, "providers: expected an object, got an array"},
		{`{"providers": {"x": {"type": "openai", "max_tokens": "1"}}}`, "providers.x.max_tokens: expected a whole number"},
		{`{"providers": {"x": {"type": "openai", "api_key_cmd": "security"}}}`, "providers.x.api_key_cmd: expected an array"},
		{`{"providers": {"x": "openai"}}`, "providers.x: expected an object"},
		{`[1]`, "must contain a JSON object"},
	}
	for _, tt := range tests {
		err := loadErr(t, tt.json)
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%s) = %v, want it to contain %q", tt.json, err, tt.want)
		}
	}
	// A value of the wrong type is never echoed (it could be a key).
	err := loadErr(t, `{"providers": {"x": {"type": "openai", "api_key": 987654321987, "max_tokens": 12345.678}}}`)
	if strings.Contains(err.Error(), "987654321987") || strings.Contains(err.Error(), "12345.678") {
		t.Errorf("error echoes a value: %v", err)
	}
}

func TestLoadSyntaxErrors(t *testing.T) {
	tests := []struct{ json, want string }{
		{"{\n  \"mode\": \"ask\",\n  \"max_steps\": ,\n}", "line 3, column 16"},
		{"x", "line 1, column 1"},
		{"{\"mode\": \"ask\",\n\"x\": tru}", "line 2, column 9"},
		{"", "empty"},
		{`{"mode": "ask"`, "unexpected end"},
		{`{"mode": "ask"} {"mode": "yolo"}`, "unexpected data"},
	}
	for _, tt := range tests {
		err := loadErr(t, tt.json)
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%q) = %v, want it to contain %q", tt.json, err, tt.want)
		}
	}
}

func TestLoadMode(t *testing.T) {
	for _, m := range core.Modes {
		cfg, _ := mustLoad(t, fmt.Sprintf(`{"mode": %q}`, m))
		if cfg.Mode != m {
			t.Errorf("mode %q loaded as %q", m, cfg.Mode)
		}
	}
	for _, bad := range []string{"", "YOLO", "auto"} {
		err := loadErr(t, fmt.Sprintf(`{"mode": %q}`, bad))
		if !strings.Contains(err.Error(), "mode") {
			t.Errorf("mode %q: error does not mention mode: %v", bad, err)
		}
	}
}

func TestLoadValidation(t *testing.T) {
	tests := []struct{ json, want string }{
		{`{"max_steps": 0}`, "max_steps"},
		{`{"bash_timeout_sec": -1}`, "bash_timeout_sec"},
		{`{"bash_timeout_sec": 9999999999}`, "bash_timeout_sec"},
		{`{"default_provider": "nope"}`, `default_provider "nope"`},
		{`{"providers": {"x": {"model": "m"}}}`, "providers.x.type is required"},
		{`{"providers": {"x": {"type": "deepseek"}}}`, `unknown type "deepseek"`},
		{`{"providers": {"x": {"type": "openai", "base_url": "ftp://h"}}}`, "providers.x.base_url"},
		{`{"providers": {"x": {"type": "openai", "base_url": "localhost:8080"}}}`, "providers.x.base_url"},
		{`{"providers": {"x": {"type": "openai", "api_key_cmd": [""]}}}`, "providers.x.api_key_cmd"},
		{`{"providers": {"x": {"type": "openai", "max_tokens": -5}}}`, "providers.x.max_tokens"},
		{`{"providers": {"x": {"type": "openai", "context_window": -5}}}`, "providers.x.context_window"},
		{`{"providers": {"bad name": {"type": "openai"}}}`, "invalid provider name"},
		{`{"providers": {"-x": {"type": "openai"}}}`, "invalid provider name"},
	}
	for _, tt := range tests {
		err := loadErr(t, tt.json)
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%s) = %v, want it to contain %q", tt.json, err, tt.want)
		}
	}
	// base_url is not echoed: it may carry credentials.
	err := loadErr(t, `{"providers": {"x": {"type": "openai", "base_url": "ftp://user:hunter2@h"}}}`)
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error echoes base_url: %v", err)
	}
	// A default_provider that the same file defines is fine.
	cfg, _ := mustLoad(t, `{"default_provider": "lm", "providers": {"lm": {"type": "openai", "base_url": "http://127.0.0.1:1234/v1"}}}`)
	if cfg.DefaultProvider != "lm" {
		t.Errorf("default_provider = %q", cfg.DefaultProvider)
	}
}

func TestLoadDirectoryAndTooLarge(t *testing.T) {
	if _, _, err := Load(t.TempDir()); err == nil {
		t.Error("loading a directory succeeded")
	}
	big := `{"providers": {"x": {"type": "openai", "model": "` + strings.Repeat("a", maxFileSize) + `"}}}`
	if err := loadErr(t, big); !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized file: %v", err)
	}
}

func TestLoadWarnsAboutReadableLiteralKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}
	const secret = "sk-test-literal-0123456789"
	withKey := `{"providers": {"openai": {"type": "openai", "api_key": "` + secret + `"}}}`
	without := `{"mode": "ask"}`
	tests := []struct {
		content string
		mode    os.FileMode
		warn    bool
	}{
		{withKey, 0o644, true},
		{withKey, 0o640, true},
		{withKey, 0o604, true},
		{withKey, 0o600, false},
		{withKey, 0o400, false},
		{without, 0o644, false},
	}
	for _, tt := range tests {
		path := writeConfig(t, tt.content, tt.mode)
		_, warns, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(warns, "\n")
		if got := strings.Contains(joined, "chmod 600"); got != tt.warn {
			t.Errorf("mode %04o key=%v: warnings %q, want warning=%v", tt.mode, tt.content == withKey, warns, tt.warn)
		}
		if strings.Contains(joined, secret) {
			t.Errorf("warning contains the key: %q", joined)
		}
	}
}

func TestLoadWarnsAboutPlainHTTPWithKey(t *testing.T) {
	stubEnv(t, map[string]string{"REMOTE_KEY": "k-remote-123456"})
	_, warns := mustLoad(t, `{"providers": {
		"remote": {"type": "openai", "base_url": "http://10.0.0.5:8000/v1", "api_key_env": "REMOTE_KEY"},
		"remote-nokey": {"type": "openai", "base_url": "http://10.0.0.6:8000/v1", "api_key_env": "UNSET"},
		"local": {"type": "openai", "base_url": "http://localhost:8000/v1", "api_key_env": "REMOTE_KEY"},
		"tls": {"type": "openai", "base_url": "https://example.com/v1", "api_key_env": "REMOTE_KEY"}
	}}`)
	if len(warns) != 1 || !strings.Contains(warns[0], `"remote"`) || !strings.Contains(warns[0], "10.0.0.5:8000") {
		t.Errorf("warnings = %q, want one about \"remote\"", warns)
	}
	for _, w := range warns {
		if strings.Contains(w, "k-remote-123456") {
			t.Errorf("warning contains the key: %q", w)
		}
	}
}

func TestSecretIsNeverFormatted(t *testing.T) {
	const secret = "sk-format-check-0123456789"
	e := ProviderEntry{Type: TypeOpenAI, APIKey: secret}
	c := &Config{Providers: map[string]ProviderEntry{"x": e}}
	for _, s := range []string{
		fmt.Sprint(e), fmt.Sprintf("%v %+v %#v %s %q %x", e, e, e, e.APIKey, e.APIKey, e.APIKey),
		fmt.Sprintf("%v %+v %#v", c, c, *c),
	} {
		if strings.Contains(s, secret) || strings.Contains(s, fmt.Sprintf("%x", secret)) {
			t.Errorf("formatted output contains the key: %s", s)
		}
	}
}

func TestWriteDefault(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "thane")
	path := filepath.Join(dir, "config.json")
	if err := WriteDefault(path); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("file mode = %04o, want 0600", st.Mode().Perm())
		}
		dst, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if dst.Mode().Perm() != 0o700 {
			t.Errorf("dir mode = %04o, want 0700", dst.Mode().Perm())
		}
	}
	// The written file loads back to exactly the defaults.
	cfg, warns, err := Load(path)
	if err != nil || len(warns) != 0 {
		t.Fatalf("Load = %v, %v", warns, err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Errorf("round trip differs:\n%+v\n%+v", cfg, Default())
	}
	// It refuses to overwrite, and leaves the existing file alone.
	if err := os.WriteFile(path, []byte(`{"mode":"yolo"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteDefault(path); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second WriteDefault = %v, want 'already exists'", err)
	}
	if b, _ := os.ReadFile(path); string(b) != `{"mode":"yolo"}` {
		t.Errorf("existing file was changed: %s", b)
	}
	if err := WriteDefault(""); err == nil {
		t.Error("WriteDefault(\"\") succeeded")
	}
}

func TestWriteDefaultRefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	link := filepath.Join(dir, "config.json")
	if err := os.Symlink(target, link); err != nil { // dangling link
		t.Fatal(err)
	}
	if err := WriteDefault(link); err == nil {
		t.Error("WriteDefault followed a symlink")
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("symlink target was created")
	}
}

func TestDefaultPathAndDataDir(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "u")
	tests := []struct {
		name    string
		env     map[string]string
		home    string
		path    string
		dataDir string
	}{
		{name: "home fallback", home: home,
			path:    filepath.Join(home, ".config", "thane", "config.json"),
			dataDir: filepath.Join(home, ".local", "share", "thane")},
		{name: "THANE_CONFIG wins", home: home,
			env:     map[string]string{"THANE_CONFIG": "/etc/thane.json", "XDG_CONFIG_HOME": "/xdg/config"},
			path:    "/etc/thane.json",
			dataDir: filepath.Join(home, ".local", "share", "thane")},
		{name: "XDG vars", home: home,
			env:     map[string]string{"XDG_CONFIG_HOME": "/xdg/config", "XDG_DATA_HOME": "/xdg/data"},
			path:    filepath.Join("/xdg/config", "thane", "config.json"),
			dataDir: filepath.Join("/xdg/data", "thane")},
		{name: "relative XDG ignored", home: home,
			env:     map[string]string{"XDG_CONFIG_HOME": "rel/config", "XDG_DATA_HOME": "rel/data"},
			path:    filepath.Join(home, ".config", "thane", "config.json"),
			dataDir: filepath.Join(home, ".local", "share", "thane")},
		{name: "no home", path: "", dataDir: ""},
		{name: "no home but XDG", env: map[string]string{"XDG_CONFIG_HOME": "/x", "XDG_DATA_HOME": "/y"},
			path: filepath.Join("/x", "thane", "config.json"), dataDir: filepath.Join("/y", "thane")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubEnv(t, tt.env)
			stubHome(t, tt.home)
			if got := DefaultPath(); got != tt.path {
				t.Errorf("DefaultPath = %q, want %q", got, tt.path)
			}
			if got := DataDir(); got != tt.dataDir {
				t.Errorf("DataDir = %q, want %q", got, tt.dataDir)
			}
		})
	}
}
