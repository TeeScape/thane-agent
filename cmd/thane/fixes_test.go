package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/agent"
	"github.com/TeeScape/thane-agent/internal/config"
	"github.com/TeeScape/thane-agent/internal/provider/ollama"
	"github.com/TeeScape/thane-agent/internal/tools"
	"github.com/TeeScape/thane-agent/internal/ui"
)

// F3: an ollama entry without context_window gives the agent the window
// the adapter actually uses, not 0 (= no compaction).
func TestBuildProviderOllamaDefaultWindow(t *testing.T) {
	cfg := config.Default()
	cfg.Providers["mine"] = config.ProviderEntry{Type: config.TypeOllama, Model: "qwen2.5:3b", BaseURL: "http://127.0.0.1:11434"}
	if _, window, err := buildProvider(cfg, "mine", ""); err != nil || window != ollama.DefaultContextWindow {
		t.Fatalf("window %d, %v; want %d", window, err, ollama.DefaultContextWindow)
	}
	cfg.Providers["small"] = config.ProviderEntry{Type: config.TypeOllama, Model: "m", ContextWindow: 4096}
	if _, window, err := buildProvider(cfg, "small", ""); err != nil || window != 4096 {
		t.Fatalf("explicit window: %d, %v", window, err)
	}
}

// H5: -p exits 3 at the step limit, with a hint that fits -p.
func TestOnceExitCode(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	if code := onceExitCode(ctx, fmt.Errorf("agent: %w", agent.ErrStepLimit), true, &buf); code != 3 {
		t.Fatalf("step limit: code %d", code)
	}
	if s := buf.String(); !strings.Contains(s, "raise -max-steps") || !strings.Contains(s, `thane -c -p "continue"`) || strings.Contains(s, "send a message") {
		t.Errorf("hint %q", s)
	}
	buf.Reset()
	onceExitCode(ctx, agent.ErrStepLimit, false, &buf)
	if strings.Contains(buf.String(), "thane -c") {
		t.Errorf("suggests -c without a saved session: %q", buf.String())
	}
	if code := onceExitCode(ctx, nil, true, &buf); code != exitOK {
		t.Errorf("nil: %d", code)
	}
	if code := onceExitCode(ctx, errors.New("boom"), true, &buf); code != exitError {
		t.Errorf("error: %d", code)
	}
	if code := onceExitCode(ctx, context.Canceled, true, &buf); code != exitInterrupt {
		t.Errorf("cancelled: %d", code)
	}
}

// H6: the firstLine wrapper forwards the no-history read, after giving
// out its first line.
type histReader struct {
	scripted
	noHist int
}

func (r *histReader) ReadLineNoHistory(p string) (string, error) {
	r.noHist++
	return r.ReadLine(p)
}

func TestFirstLineForwardsNoHistory(t *testing.T) {
	next := &histReader{scripted: scripted{"y"}}
	var out strings.Builder
	var r ui.NoHistoryReader = &firstLine{line: "first", next: next, out: &out}
	if l, err := r.ReadLineNoHistory("> "); err != nil || l != "first" {
		t.Fatalf("first: %q %v", l, err)
	}
	if l, err := r.ReadLineNoHistory("> "); err != nil || l != "y" || next.noHist != 1 {
		t.Fatalf("second: %q %v (no-history reads %d)", l, err, next.noHist)
	}
	// A next reader without the method is read normally.
	plain := &scripted{"n"}
	r = &firstLine{line: "first", used: true, next: plain, out: &out}
	if l, err := r.ReadLineNoHistory("> "); err != nil || l != "n" {
		t.Fatalf("plain next: %q %v", l, err)
	}
}

// realTemp is a temporary directory with symlinks resolved (macOS /var).
func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// A2/D3: thane's config and data directories become sensitive for the file
// tools, also when they are reached through the workspace.
func TestProtectThaneDirs(t *testing.T) {
	tmp := realTemp(t)
	home := filepath.Join(tmp, "home")
	project := filepath.Join(home, "proj")
	cfgDir := filepath.Join(tmp, "dotfiles", "thanecfg") // a non-standard place (-config / THANE_CONFIG)
	data := filepath.Join(home, "xdg-data", "thane")     // not created yet
	mkdirs(t, project, cfgDir)
	cfgPath := filepath.Join(cfgDir, "config.json")

	ws, err := tools.NewWorkspace(project)
	if err != nil {
		t.Fatal(err)
	}
	if w := protectThaneDirs(ws, home, cfgPath, data, filepath.Join(data, "history")); len(w) != 0 {
		t.Errorf("warnings for an ordinary project: %q", w)
	}
	for _, p := range []string{cfgPath, filepath.Join(data, "history"), filepath.Join(data, "sessions", "abc.json")} {
		if !tools.IsSensitive(p) {
			t.Errorf("%s not sensitive", p)
		}
	}
	for _, p := range []string{filepath.Join(project, "main.go"), filepath.Join(tmp, "dotfiles", "other.txt")} {
		if tools.IsSensitive(p) {
			t.Errorf("%s sensitive", p)
		}
	}

	// The workspace is the home directory: warned.
	if ws, err = tools.NewWorkspace(home); err != nil {
		t.Fatal(err)
	}
	w := protectThaneDirs(ws, home, cfgPath, data, filepath.Join(data, "history"))
	if len(w) != 1 || !strings.Contains(w[0], "home directory") {
		t.Errorf("home workspace warnings %q", w)
	}

	// An extra directory that holds thane's data: warned, and protected.
	mkdirs(t, filepath.Join(home, "xdg-data"))
	if ws, err = tools.NewWorkspace(project, filepath.Join(home, "xdg-data")); err != nil {
		t.Fatal(err)
	}
	w = protectThaneDirs(ws, home, cfgPath, data, "")
	if len(w) != 1 || !strings.Contains(w[0], "contains thane's own files") {
		t.Errorf("-add-dir warnings %q", w)
	}
}

// A config file inside the workspace (-config ./thane.json) must not turn the
// whole workspace into secrets; it is reported instead.
func TestProtectThaneDirsConfigInWorkspace(t *testing.T) {
	tmp := realTemp(t)
	project := filepath.Join(tmp, "proj2")
	mkdirs(t, project)
	ws, err := tools.NewWorkspace(project)
	if err != nil {
		t.Fatal(err)
	}
	w := protectThaneDirs(ws, "", filepath.Join(project, "thane.json"), filepath.Join(tmp, "data2", "thane"), "")
	if tools.IsSensitive(filepath.Join(project, "main.go")) {
		t.Fatal("the whole workspace was made sensitive")
	}
	if len(w) != 1 || !strings.Contains(w[0], "config file") || !strings.Contains(w[0], "inside the workspace") {
		t.Errorf("warnings %q", w)
	}
	if !tools.IsSensitive(filepath.Join(tmp, "data2", "thane", "sessions", "x.json")) {
		t.Error("data dir not protected")
	}
}
