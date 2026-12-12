package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/jobs"
)

func TestNoSessionConflicts(t *testing.T) {
	if err := validateOptions(&options{noSess: true, cont: true}); err == nil {
		t.Error("-no-session with -c accepted")
	}
	if err := validateOptions(&options{noSess: true, resume: "x"}); err == nil {
		t.Error("-no-session with -resume accepted")
	}
	if err := validateOptions(&options{noSess: true}); err != nil {
		t.Error(err)
	}
}

func TestJobsInitListDryRun(t *testing.T) {
	dir := t.TempDir()
	jobsFile := filepath.Join(dir, "jobs.json")
	cfgFile := filepath.Join(dir, "config.json")
	var out, errb bytes.Buffer
	if code := cmdJobs([]string{"init", "-jobs", jobsFile}, &out, &errb); code != exitOK {
		t.Fatalf("init: %d %s", code, errb.String())
	}
	if code := cmdJobs([]string{"init", "-jobs", jobsFile}, &out, &errb); code == exitOK {
		t.Fatal("init overwrote an existing file")
	}
	out.Reset()
	if code := cmdJobs([]string{"list", "-jobs", jobsFile}, &out, &errb); code != exitOK {
		t.Fatalf("list: %d %s", code, errb.String())
	}
	for _, want := range []string{"review-go", "private-notes", "disabled"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list lacks %q:\n%s", want, out.String())
		}
	}
	// Every template job is disabled: run does nothing.
	out.Reset()
	if code := cmdJobs([]string{"run", "-dry-run", "-jobs", jobsFile, "-config", cfgFile}, &out, &errb); code != exitOK {
		t.Fatalf("run: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "no enabled jobs") {
		t.Errorf("run output: %s", out.String())
	}
	if code := cmdJobs([]string{"run", "-jobs", jobsFile, "-config", cfgFile, "nope"}, &out, &errb); code == exitOK {
		t.Error("an unknown job name was accepted")
	}
}

// fakeThane writes a shell script standing in for the thane binary.
func fakeThane(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	p := filepath.Join(t.TempDir(), "thane")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSelfAskerArgsAndExitCodes(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	self := fakeThane(t, `echo "$@" > `+argsFile+`; cat; exit 0`)
	ask := selfAsker(self, "/cfg.json")
	ans, err := ask(context.Background(), jobs.Request{Provider: "ollama", Model: "qwen", Dir: t.TempDir(), Prompt: "hello", MaxSteps: 4})
	if err != nil || ans != "hello" {
		t.Fatalf("answer %q, err %v", ans, err)
	}
	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"-config /cfg.json", "-p", "-mode readonly", "-no-session", "-provider ollama", "-model qwen", "-max-steps 4"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}

	partial := selfAsker(fakeThane(t, `echo half; exit 3`), "")
	ans, err = partial(context.Background(), jobs.Request{Provider: "p", Dir: t.TempDir(), Prompt: "x", MaxSteps: 1})
	if !errors.Is(err, jobs.ErrPartial) || strings.TrimSpace(ans) != "half" {
		t.Errorf("exit 3: %q %v", ans, err)
	}

	failing := selfAsker(fakeThane(t, `echo "thane: warning: w" >&2; echo "thane: connection refused" >&2; exit 1`), "")
	_, err = failing(context.Background(), jobs.Request{Provider: "p", Dir: t.TempDir(), Prompt: "x", MaxSteps: 1})
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("exit 1: %v", err)
	}
}

func TestTailBuffer(t *testing.T) {
	b := tailBuffer{max: 5}
	b.Write([]byte("abc"))
	b.Write([]byte("defg"))
	if b.String() != "cdefg" {
		t.Errorf("tail: %q", b.String())
	}
	h := tailBuffer{max: 5, head: true}
	h.Write([]byte("abc"))
	h.Write([]byte("defg"))
	if h.String() != "abcde" {
		t.Errorf("head: %q", h.String())
	}
}
