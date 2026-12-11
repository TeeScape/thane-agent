//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// mkfifo makes a named pipe, skipping the test where that is impossible.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
}

// promptWithin runs SystemPrompt and fails if it blocks.
func promptWithin(t *testing.T, build func() (string, []string), fifos ...string) (string, []string) {
	t.Helper()
	type out struct {
		p     string
		notes []string
	}
	done := make(chan out, 1)
	go func() {
		p, n := build()
		done <- out{p, n}
	}()
	select {
	case o := <-done:
		return o.p, o.notes
	case <-time.After(5 * time.Second):
		releaseFIFOs(done, fifos)
		t.Fatal("SystemPrompt blocked on a FIFO instruction file")
		return "", nil
	}
}

// releaseFIFOs ends a goroutine blocked opening FIFOs for reading: it opens
// each one for writing (which lets a waiting reader's open return) until
// done delivers, since the goroutine may block again on the next FIFO.
func releaseFIFOs[T any](done <-chan T, fifos []string) {
	for i := 0; i < 200; i++ {
		for _, f := range fifos {
			if w, err := os.OpenFile(f, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				w.Close()
			}
		}
		select {
		case <-done:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestSystemPromptDoesNotBlockOnFIFO: opening a FIFO for reading blocks
// until a writer appears, where Ctrl-C cannot reach, and SystemPrompt runs
// on every message. FIFO instruction files are skipped at once instead.
func TestSystemPromptDoesNotBlockOnFIFO(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	ws := newWorkspace(t)
	agents := filepath.Join(ws.Root, "AGENTS.md")
	pipe := filepath.Join(ws.Root, "docs", "pipe")
	global := filepath.Join(cfg, "thane", "AGENTS.md")
	mkfifo(t, agents)
	mkfifo(t, pipe)
	mkfifo(t, global)
	// THANE.md is a symlink to a FIFO inside the workspace.
	if err := os.Symlink(pipe, filepath.Join(ws.Root, "THANE.md")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ws.Root, "CLAUDE.md"), "claude rules")

	p, notes := promptWithin(t, func() (string, []string) { return buildSystemPrompt(ws, nil, day) }, agents, pipe, global)
	if !strings.Contains(p, "claude rules") {
		t.Fatal("must fall through to CLAUDE.md")
	}
	if len(notes) != 3 || !strings.Contains(notes[0], "AGENTS.md") || !strings.Contains(notes[1], "THANE.md") ||
		!strings.Contains(notes[2], global) || !strings.Contains(notes[0], "not a regular file") {
		t.Fatalf("notes %q", notes)
	}

	// The global file may be a symlink; one to a FIFO is skipped too.
	os.Remove(global)
	if err := os.Symlink(pipe, global); err != nil {
		t.Fatal(err)
	}
	p, _ = promptWithin(t, func() (string, []string) { return buildSystemPrompt(nil, nil, day) }, pipe)
	if strings.Contains(p, "own instructions") {
		t.Fatal("FIFO global file used")
	}
}

// TestReadCappedOpenDoesNotBlock covers the open itself, for a file that
// passes the type check and is then swapped for a FIFO: openNoBlock must
// return at once and the post-open check must refuse it.
func TestReadCappedOpenDoesNotBlock(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe")
	mkfifo(t, pipe)
	done := make(chan error, 1)
	go func() {
		f, err := openNoBlock(pipe)
		if err == nil {
			var st os.FileInfo
			if st, err = f.Stat(); err == nil && st.Mode().IsRegular() {
				err = errNotRegular
			}
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("openNoBlock on a FIFO: %v", err)
		}
	case <-time.After(5 * time.Second):
		releaseFIFOs(done, []string{pipe})
		t.Fatal("openNoBlock blocked on a FIFO")
	}
	// Regular files still read normally through the non-blocking open.
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	write(t, file, "rules")
	if s, err := readCapped(file, false); err != nil || s != "rules" {
		t.Fatalf("readCapped = %q, %v", s, err)
	}
}
