package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/session"
)

// TestReportFork: -c / -resume of a session held by another live thane
// process continue it under a new id, and thane says so on stderr.
func TestReportFork(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	ws := t.TempDir()
	cur := func() (string, string) { return "p", "m" }

	a, err := session.NewRecorder(dir, ws, cur)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Save([]llm.Message{llm.UserText("hello")}); err != nil {
		t.Fatal(err)
	}
	id := a.CurrentID()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	// Not locked: resumed in place, no warning.
	b, err := session.NewRecorder(dir, ws, cur)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Resume(id); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	reportFork(b, &out)
	if out.Len() != 0 {
		t.Fatalf("unexpected warning: %q", out.String())
	}
	b.Close()

	// Locked by another live process (the test's parent, the go command).
	other := os.Getppid()
	lock := filepath.Join(dir, id+".lock")
	if err := os.WriteFile(lock, []byte(strconv.Itoa(other)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := session.NewRecorder(dir, ws, cur)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	h, err := c.Resume(id)
	if err != nil || len(h) != 1 {
		t.Fatalf("Resume = %d messages, %v", len(h), err)
	}
	out.Reset()
	reportFork(c, &out)
	got := out.String()
	want := "session " + id + " is in use by another thane process (pid " + strconv.Itoa(other) + "); continuing in a new session " + c.CurrentID()
	if !strings.Contains(got, want) || c.CurrentID() == id {
		t.Fatalf("warning %q, want it to contain %q", got, want)
	}
}
