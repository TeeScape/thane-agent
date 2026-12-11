package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// runCmds runs the REPL over lines followed by /exit and returns the
// output after the banner line.
func runCmds(t *testing.T, eng *fakeEngine, o func(*Options), lines ...string) string {
	t.Helper()
	out := runScript(t, eng, o, append(lines, "/exit")...)
	_, rest, _ := strings.Cut(out, "\n")
	return rest
}

func TestCommandHelp(t *testing.T) {
	out := runCmds(t, newFakeEngine(), nil, "/help")
	for _, h := range helpText {
		if !strings.Contains(out, h[0]) || !strings.Contains(out, h[1]) {
			t.Errorf("help lacks %q", h[0])
		}
	}
	for _, cmd := range []string{"/help", "/provider", "/model", "/mode", "/clear", "/compact", "/usage", "/sessions", "/resume", "/tools", "/exit"} {
		if !strings.Contains(out, "  "+cmd) {
			t.Errorf("help lacks %s", cmd)
		}
	}
}

func TestCommandUnknownAndExit(t *testing.T) {
	eng := newFakeEngine()
	out := runCmds(t, eng, nil, "/clera", "/quit", "not reached")
	if out != "unknown command /clera (try /help)\n" {
		t.Fatalf("got %q", out)
	}
	if len(eng.inputs) != 0 {
		t.Fatal("unknown command sent to the model")
	}
}

func TestCommandProvider(t *testing.T) {
	eng := newFakeEngine()
	eng.prov = &fakeProvider{name: "anthropic", model: "claude-opus-5-5"}
	var asked []string
	switchTo := func(name string) (llm.Provider, int, error) {
		asked = append(asked, name)
		if name == "gemini" {
			return &fakeProvider{name: "gemini", model: "gemini-pro-latest"}, 1000000, nil
		}
		return nil, 0, errors.New("unknown provider " + name)
	}
	out := runCmds(t, eng, func(o *Options) {
		o.ProviderNames = []string{"anthropic", "gemini", "ollama"}
		o.SwitchProvider = switchTo
	}, "/provider", "/provider gemini", "/provider nope", "/provider a b")
	want := "provider: anthropic/claude-opus-5-5\n" +
		"  * anthropic\n    gemini\n    ollama\n" +
		"provider: gemini/gemini-pro-latest\n" +
		"unknown provider nope\n" +
		"usage: /provider [name]\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	if eng.prov.Name() != "gemini" || eng.window != 1000000 {
		t.Fatalf("provider not switched: %s %d", eng.prov.Name(), eng.window)
	}
	if strings.Join(asked, ",") != "gemini,nope" {
		t.Fatalf("asked %q", asked)
	}

	// Without SwitchProvider.
	out = runCmds(t, newFakeEngine(), nil, "/provider x")
	if out != "switching providers is not available\n" {
		t.Fatalf("got %q", out)
	}
}

func TestCommandModel(t *testing.T) {
	eng := newFakeEngine()
	p := &listingProvider{fakeProvider: fakeProvider{name: "openai", model: "b"}, models: []string{"c", "a", "b"}}
	eng.prov = p
	out := runCmds(t, eng, nil, "/model", "/model gpt-x", "/model a b")
	want := "model: openai/b\n" +
		"    a\n  * b\n    c\n" +
		"model: openai/gpt-x\n" +
		"usage: /model [name]\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	if p.model != "gpt-x" {
		t.Fatalf("model %q", p.model)
	}

	// Listing fails.
	p.err = errors.New("HTTP 401")
	out = runCmds(t, eng, nil, "/model")
	if out != "model: openai/gpt-x\nerror: listing models: HTTP 401\n" {
		t.Fatalf("got %q", out)
	}

	// Listing gets a deadline and runs under an interruptible context.
	p.list = func(ctx context.Context) ([]string, error) {
		if _, ok := ctx.Deadline(); !ok {
			return nil, errors.New("no deadline")
		}
		cancelRun(ctx) // as Ctrl-C would
		return nil, ctx.Err()
	}
	out = runCmds(t, eng, nil, "/model")
	if out != "model: openai/gpt-x\ncancelled\n" {
		t.Fatalf("got %q", out)
	}

	// A provider that cannot list.
	out = runCmds(t, newFakeEngine(), nil, "/model")
	if out != "model: fake/m1\nthis provider cannot list its models; set one with /model <name>\n" {
		t.Fatalf("got %q", out)
	}
}

func TestCommandMode(t *testing.T) {
	eng := newFakeEngine()
	out := runCmds(t, eng, nil, "/mode", "/mode auto-edit", "/mode yolo", "/mode root")
	want := "mode: ask\n" +
		"    readonly   " + modeHelp[core.ModeReadOnly] + "\n" +
		"  * ask        " + modeHelp[core.ModeAsk] + "\n" +
		"    auto-edit  " + modeHelp[core.ModeAutoEdit] + "\n" +
		"    yolo       " + modeHelp[core.ModeYolo] + "\n" +
		"mode: auto-edit\n" +
		"mode: yolo\n" +
		"tools now run without asking; sensitive actions still ask\n" +
		`unknown mode "root" (want readonly, ask, auto-edit or yolo)` + "\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	if eng.mode != core.ModeYolo {
		t.Fatalf("mode %q", eng.mode)
	}
}

func TestCommandClear(t *testing.T) {
	eng := newFakeEngine()
	eng.history = []llm.Message{llm.UserText("old")}
	s := &fakeSessions{cur: "old-session"}
	out := runCmds(t, eng, func(o *Options) { o.Sessions = s }, "/clear")
	if out != "started a new conversation\n" {
		t.Fatalf("got %q", out)
	}
	if eng.resets != 1 || len(eng.history) != 0 || s.news != 1 {
		t.Fatalf("resets=%d history=%d news=%d", eng.resets, len(eng.history), s.news)
	}
	// Without a session store.
	runScript(t, eng, nil, "/clear")
	if eng.resets != 2 {
		t.Fatal("not reset")
	}
}

func TestCommandCompact(t *testing.T) {
	eng := newFakeEngine()
	out := runCmds(t, eng, nil, "/compact")
	if out != "nothing to compact\n" || eng.compacts != 0 {
		t.Fatalf("got %q (compacts %d)", out, eng.compacts)
	}

	eng.history = []llm.Message{llm.UserText("hi")}
	eng.compact = func(ctx context.Context, obs core.Observer) error {
		obs.OnInfo("summarising")
		return nil
	}
	out = runCmds(t, eng, nil, "/compact")
	if out != "summarising\nconversation compacted\n" || eng.compacts != 1 {
		t.Fatalf("got %q", out)
	}

	eng.compact = func(ctx context.Context, obs core.Observer) error { return errors.New("model refused") }
	out = runCmds(t, eng, nil, "/compact")
	if out != "error: model refused\n" {
		t.Fatalf("got %q", out)
	}
}

func TestCommandUsage(t *testing.T) {
	eng := newFakeEngine()
	eng.stats = core.Stats{Requests: 4,
		Usage:           llm.Usage{InputTokens: 12000, OutputTokens: 800, CacheReadTokens: 9000, CacheWriteTokens: 100},
		LastInputTokens: 50000, ContextWindow: 200000}
	out := runCmds(t, eng, nil, "/usage")
	want := "requests  4\n" +
		"input     12000 tokens (cache read 9000, cache write 100)\n" +
		"output    800 tokens\n" +
		"context   50000 of 200000 tokens (25%)\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	eng.stats = core.Stats{Requests: 1, Usage: llm.Usage{InputTokens: 10}, LastInputTokens: 10}
	out = runCmds(t, eng, nil, "/usage")
	if !strings.Contains(out, "input     10 tokens\n") || !strings.Contains(out, "context   10 tokens (window unknown)\n") {
		t.Fatalf("got %q", out)
	}
}

func TestCommandSessions(t *testing.T) {
	updated := time.Date(2026, 12, 10, 15, 30, 0, 0, time.Local)
	s := &fakeSessions{
		cur: "20261210-153045-ab12",
		list: []core.SessionInfo{
			{ID: "20261210-153045-ab12", Title: "Fix the\nlogin bug", Provider: "anthropic", Model: "claude-opus-5-5", Updated: updated, Messages: 12},
			{ID: "20261209-101010-cd34", Title: "Add tests", Provider: "ollama", Model: "qwen2.5:3b", Updated: updated, Messages: 3},
		},
	}
	out := runCmds(t, newFakeEngine(), func(o *Options) { o.Sessions = s }, "/sessions")
	want := "* 20261210-153045-ab12  2026-12-10 15:30  anthropic/claude-opus-5-5  12 msgs  Fix the ↵ login bug\n" +
		"  20261209-101010-cd34  2026-12-10 15:30  ollama/qwen2.5:3b  3 msgs  Add tests\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}

	s.list = nil
	out = runCmds(t, newFakeEngine(), func(o *Options) { o.Sessions = s }, "/sessions")
	if out != "no saved sessions for this workspace\n" {
		t.Fatalf("got %q", out)
	}
	s.listErr = errors.New("permission denied")
	out = runCmds(t, newFakeEngine(), func(o *Options) { o.Sessions = s }, "/sessions")
	if out != "listing sessions: permission denied\n" {
		t.Fatalf("got %q", out)
	}
	out = runCmds(t, newFakeEngine(), nil, "/sessions", "/resume x")
	if out != "sessions are not being saved\nsessions are not being saved\n" {
		t.Fatalf("got %q", out)
	}
}

func TestCommandResume(t *testing.T) {
	h := []llm.Message{llm.UserText("hi"), {Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "hello"}}}}
	s := &fakeSessions{cur: "new", hist: map[string][]llm.Message{"20261209-101010-cd34": h}}
	eng := newFakeEngine()
	out := runCmds(t, eng, func(o *Options) { o.Sessions = s },
		"/resume", "/resume 20261209-101010-cd34", "/resume missing")
	want := "usage: /resume <id>\n" +
		"resumed 20261209-101010-cd34 (2 messages)\n" +
		"no session missing\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	if len(eng.history) != 2 || eng.history[1].Text() != "hello" {
		t.Fatalf("history %+v", eng.history)
	}
}

// forkingSessions forks every Resume, as internal/session does when
// another live thane process holds the session.
type forkingSessions struct {
	fakeSessions
	from string
	pid  int
}

func (s *forkingSessions) Resume(id string) ([]llm.Message, error) {
	h, err := s.fakeSessions.Resume(id)
	if err == nil {
		s.from, s.cur = id, "forked-id"
	}
	return h, err
}

func (s *forkingSessions) ForkedFrom() (string, int, bool) { return s.from, s.pid, s.from != "" }

func TestCommandResumeReportsFork(t *testing.T) {
	h := []llm.Message{llm.UserText("hi")}
	s := &forkingSessions{fakeSessions: fakeSessions{cur: "new", hist: map[string][]llm.Message{"abc": h}}, pid: 4242}
	out := runCmds(t, newFakeEngine(), func(o *Options) { o.Sessions = s }, "/resume abc")
	want := "resumed forked-id (1 messages)\n" +
		"session abc is in use by another thane process (pid 4242); continuing in a new session forked-id\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
}

func TestCommandTools(t *testing.T) {
	reg := tools.NewRegistry(
		fakeTool{"read_file", "Read a file.\nMore detail here."},
		fakeTool{"bash", "Run a shell command."},
	)
	out := runCmds(t, newFakeEngine(), func(o *Options) { o.Tools = reg }, "/tools")
	want := "  read_file    Read a file.\n  bash         Run a shell command.\n"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
	out = runCmds(t, newFakeEngine(), nil, "/tools")
	if out != "no tool list available\n" {
		t.Fatalf("got %q", out)
	}
}
