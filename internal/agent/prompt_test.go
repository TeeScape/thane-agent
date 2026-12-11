package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/tools"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newWorkspace(t *testing.T, extra ...string) *tools.Workspace {
	t.Helper()
	ws, err := tools.NewWorkspace(t.TempDir(), extra...)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

var day = time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)

func TestSystemPromptBasics(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	extra := t.TempDir()
	ws := newWorkspace(t, extra)
	p := SystemPrompt(ws, []string{"read_file", "bash"}, day)
	for _, want := range []string{
		"You are thane",
		runtime.GOOS + "/" + runtime.GOARCH,
		"Workspace root: " + ws.Root,
		ws.Extra[0],
		"not a git repository",
		"Thursday, 10 December 2026",
		"Read a file before editing it",
		"Prefer edit_file",
		"Never read, print or send secrets",
		"Answer in the user's language",
		"You can call: read_file, bash.",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt misses %q", want)
		}
	}
	if strings.Contains(p, "Project instructions") || strings.Contains(p, "own instructions") {
		t.Error("no instruction files exist")
	}

	if err := os.Mkdir(filepath.Join(ws.Root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if p := SystemPrompt(ws, nil, day); !strings.Contains(p, "is a git repository") || !strings.Contains(p, "No tools are available") {
		t.Error("git repo or no-tools line missing")
	}
	if p := SystemPrompt(nil, nil, day); !strings.Contains(p, "You are thane") || strings.Contains(p, "Workspace root") {
		t.Error("nil workspace")
	}
}

func TestSystemPromptInstructionPrecedence(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := newWorkspace(t)
	write(t, filepath.Join(ws.Root, "AGENTS.md"), "agents rules")
	write(t, filepath.Join(ws.Root, "THANE.md"), "thane rules")
	write(t, filepath.Join(ws.Root, "CLAUDE.md"), "claude rules")

	check := func(want string, not ...string) {
		t.Helper()
		p := SystemPrompt(ws, nil, day)
		if !strings.Contains(p, want) {
			t.Fatalf("prompt misses %q", want)
		}
		for _, n := range not {
			if strings.Contains(p, n) {
				t.Fatalf("prompt contains %q", n)
			}
		}
	}
	check("agents rules", "thane rules", "claude rules")
	if !strings.Contains(SystemPrompt(ws, nil, day), "Project instructions (AGENTS.md") {
		t.Fatal("header must name the file")
	}
	os.Remove(filepath.Join(ws.Root, "AGENTS.md"))
	check("thane rules", "agents rules", "claude rules")
	os.Remove(filepath.Join(ws.Root, "THANE.md"))
	check("claude rules", "agents rules", "thane rules")

	// A blank AGENTS.md does not hide the next file.
	write(t, filepath.Join(ws.Root, "AGENTS.md"), "  \n")
	check("claude rules")
}

func TestSystemPromptInstructionCap(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := newWorkspace(t)
	body := strings.Repeat("ก", MaxInstructionChars) + strings.Repeat("ข", 5000)
	write(t, filepath.Join(ws.Root, "AGENTS.md"), body)
	p := SystemPrompt(ws, nil, day)
	if !utf8.ValidString(p) {
		t.Fatal("invalid UTF-8")
	}
	if n := strings.Count(p, "ก"); n != MaxInstructionChars {
		t.Fatalf("kept %d characters", n)
	}
	if strings.Contains(p, "ข") || !strings.Contains(p, "truncated") {
		t.Fatal("file not cut at the cap")
	}

	exact := strings.Repeat("a", MaxInstructionChars)
	write(t, filepath.Join(ws.Root, "AGENTS.md"), exact)
	if p := SystemPrompt(ws, nil, day); !strings.Contains(p, exact) || strings.Contains(p, "truncated") {
		t.Fatal("a file at the cap must be kept whole")
	}
}

func TestSystemPromptRefusesEscapingAndSecretFiles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := newWorkspace(t)
	outside := filepath.Join(t.TempDir(), "credentials")
	write(t, outside, "TOP SECRET OUTSIDE")
	write(t, filepath.Join(ws.Root, ".env"), "API_KEY=TOP SECRET ENV")
	write(t, filepath.Join(ws.Root, "CLAUDE.md"), "claude rules")
	if err := os.Symlink(outside, filepath.Join(ws.Root, "AGENTS.md")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	if err := os.Symlink(filepath.Join(ws.Root, ".env"), filepath.Join(ws.Root, "THANE.md")); err != nil {
		t.Fatal(err)
	}
	p := SystemPrompt(ws, nil, day)
	if strings.Contains(p, "TOP SECRET") {
		t.Fatal("prompt includes a file outside the workspace or a secret")
	}
	if !strings.Contains(p, "claude rules") {
		t.Fatal("must fall through to CLAUDE.md")
	}

	// A symlink to a normal file inside the workspace is fine.
	write(t, filepath.Join(ws.Root, "docs", "agents.txt"), "linked rules")
	os.Remove(filepath.Join(ws.Root, "AGENTS.md"))
	if err := os.Symlink(filepath.Join(ws.Root, "docs", "agents.txt"), filepath.Join(ws.Root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if p := SystemPrompt(ws, nil, day); !strings.Contains(p, "linked rules") {
		t.Fatal("in-workspace symlink refused")
	}
}

func TestSystemPromptGlobalInstructions(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	ws := newWorkspace(t)
	write(t, filepath.Join(ws.Root, "AGENTS.md"), "project rules")
	write(t, filepath.Join(cfg, "thane", "AGENTS.md"), "global rules")
	p := SystemPrompt(ws, nil, day)
	pi, gi := strings.Index(p, "project rules"), strings.Index(p, "global rules")
	if pi < 0 || gi < 0 || gi < pi {
		t.Fatalf("want project then global instructions (project %d, global %d)", pi, gi)
	}

	// Without XDG_CONFIG_HOME the file is ~/.config/thane/AGENTS.md.
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, ".config", "thane", "AGENTS.md"), "home rules")
	if p := SystemPrompt(nil, nil, day); !strings.Contains(p, "home rules") {
		t.Fatal("global AGENTS.md under HOME not read")
	}

	// The global file is capped too.
	write(t, filepath.Join(home, ".config", "thane", "AGENTS.md"), strings.Repeat("z", MaxInstructionChars+10))
	if p := SystemPrompt(nil, nil, day); strings.Count(p, "z") > MaxInstructionChars+5 {
		t.Fatal("global file not capped")
	}
}

// TestSystemPromptSkipsNULFiles: a NUL byte would break every call of a
// provider that passes the system prompt on the command line (claude-cli),
// so an instruction file holding one is skipped, with a note for the user.
func TestSystemPromptSkipsNULFiles(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	ws := newWorkspace(t)
	write(t, filepath.Join(ws.Root, "AGENTS.md"), "hello\x00world")
	write(t, filepath.Join(ws.Root, "THANE.md"), "thane rules")
	write(t, filepath.Join(cfg, "thane", "AGENTS.md"), "global\x00rules")
	p, notes := buildSystemPrompt(ws, nil, day)
	if strings.ContainsRune(p, 0) || strings.Contains(p, "hello") || strings.Contains(p, "global") {
		t.Fatalf("prompt includes a file with NUL bytes:\n%q", p)
	}
	if !strings.Contains(p, "thane rules") {
		t.Fatal("must fall through to THANE.md")
	}
	if len(notes) != 2 || !strings.Contains(notes[0], "AGENTS.md in the workspace root") ||
		!strings.Contains(notes[0], "NUL") || !strings.Contains(notes[1], filepath.Join(cfg, "thane", "AGENTS.md")) {
		t.Fatalf("notes %q", notes)
	}
	if SystemPrompt(ws, nil, day) != p {
		t.Fatal("SystemPrompt and buildSystemPrompt differ")
	}

	// Missing and blank files are normal: no notes.
	os.Remove(filepath.Join(ws.Root, "AGENTS.md"))
	os.Remove(filepath.Join(cfg, "thane", "AGENTS.md"))
	write(t, filepath.Join(ws.Root, "CLAUDE.md"), " \n")
	if _, notes := buildSystemPrompt(ws, nil, day); len(notes) != 0 {
		t.Fatalf("notes %q", notes)
	}
}

// TestRunReportsSkippedInstructionFileOnce: the note about a skipped file
// reaches the user through OnInfo, once per agent, not on every message.
func TestRunReportsSkippedInstructionFileOnce(t *testing.T) {
	h := newHarness(t, core.ModeAsk)
	ws := newWorkspace(t)
	write(t, filepath.Join(ws.Root, "AGENTS.md"), "bad\x00file")
	h.agent.cfg.Workspace = ws
	h.script(textResp("a"), textResp("b"))
	for _, in := range []string{"one", "two"} {
		if err := h.run(in); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.obs.infos) != 1 || !strings.Contains(h.obs.infos[0], "AGENTS.md") {
		t.Fatalf("infos %q", h.obs.infos)
	}
	for _, r := range h.prov.requests() {
		if strings.ContainsRune(r.System, 0) {
			t.Fatal("system prompt contains NUL")
		}
	}
}
