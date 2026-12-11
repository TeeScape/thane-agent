package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

func TestREPLBannerAndExit(t *testing.T) {
	eng := newFakeEngine()
	out := runScript(t, eng, nil, "/exit", "never read")
	if want := "thane 1.0 · fake/m1 · mode ask · /work\n"; out != want {
		t.Fatalf("got %q want %q", out, want)
	}
	if len(eng.inputs) != 0 {
		t.Fatalf("ran %q", eng.inputs)
	}
}

func TestREPLEOFExits(t *testing.T) {
	eng := newFakeEngine()
	eng.prov = &fakeProvider{name: "ollama"} // no model: shown as default
	out := runScript(t, eng, func(o *Options) { o.Version = ""; o.Workspace = "" })
	if want := "thane dev · ollama/(default model) · mode ask\n\n"; out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestREPLRunStreamsAndShowsStatus(t *testing.T) {
	eng := newFakeEngine()
	eng.run = func(ctx context.Context, input string, obs core.Observer) error {
		obs.OnStreamEvent(text("hello "))
		obs.OnStreamEvent(text(input))
		obs.OnResponse(endResp("hello " + input))
		eng.stats = core.Stats{Requests: 1, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20},
			LastInputTokens: 100, ContextWindow: 10000}
		return nil
	}
	out := runScript(t, eng, nil, "  world  ", "", "   ")
	want := "thane 1.0 · fake/m1 · mode ask · /work\n" +
		"hello world\n" +
		"tokens 100 in · 20 out · context 1% of 10k\n" +
		"\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	if len(eng.inputs) != 1 || eng.inputs[0] != "world" {
		t.Fatalf("inputs %q", eng.inputs)
	}
}

func TestREPLRunErrorKeepsGoing(t *testing.T) {
	eng := newFakeEngine()
	eng.run = func(ctx context.Context, input string, obs core.Observer) error {
		if input == "first" {
			obs.OnStreamEvent(text("partial"))
			return errors.New("anthropic: HTTP 500: \x1b[2Joverloaded")
		}
		obs.OnStreamEvent(text("ok"))
		return nil
	}
	out := runScript(t, eng, nil, "first", "second")
	if !strings.Contains(out, "partial\nerror: anthropic: HTTP 500: ^[[2Joverloaded\nok\n") {
		t.Fatalf("got:\n%q", out)
	}
	if len(eng.inputs) != 2 {
		t.Fatalf("inputs %q", eng.inputs)
	}
}

// Ctrl-C while a request runs cancels that request only: the parent
// context and the next request are unaffected.
func TestREPLCtrlCCancelsOnlyTheRun(t *testing.T) {
	sigs := make(chan os.Signal, 1)
	eng := newFakeEngine()
	eng.run = func(ctx context.Context, input string, obs core.Observer) error {
		if ctx.Err() != nil {
			return errors.New("run started with a cancelled context")
		}
		if input == "long task" {
			obs.OnStreamEvent(text("working"))
			sigs <- os.Interrupt
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
				return errors.New("run was not cancelled")
			}
		}
		obs.OnStreamEvent(text("next ok"))
		return nil
	}
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	o := testOptions(eng, script("long task", "next"), &out)
	o.Interrupts = func() (<-chan os.Signal, func()) { return sigs, func() {} }
	if err := RunREPL(parent, o); err != nil {
		t.Fatalf("RunREPL: %v", err)
	}
	if parent.Err() != nil {
		t.Fatal("parent context cancelled")
	}
	if !strings.Contains(out.String(), "working\ncancelled\nnext ok\n") {
		t.Fatalf("got:\n%q", out.String())
	}
	if strings.Contains(out.String(), "error:") {
		t.Fatalf("cancellation reported as an error:\n%q", out.String())
	}
}

// A signal while no request runs is ignored.
func TestInterrupterWithoutRun(t *testing.T) {
	sigs := make(chan os.Signal)
	stopped := false
	var intr interrupter
	stop := intr.listen(func() (<-chan os.Signal, func()) { return sigs, func() { stopped = true } })
	sigs <- os.Interrupt // delivered (unbuffered) and ignored: nothing runs
	err := intr.run(context.Background(), func(ctx context.Context) error {
		sigs <- os.Interrupt
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	stop()
	if !stopped {
		t.Fatal("signal source not stopped")
	}
}

func TestREPLInterruptAtPrompt(t *testing.T) {
	eng := newFakeEngine()
	var out bytes.Buffer
	r := script().then(core.ErrInterrupt).then(core.ErrInterrupt)
	r.steps = append(r.steps, step{line: "hi"})
	if err := RunREPL(context.Background(), testOptions(eng, r, &out)); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "(Ctrl-D or /exit to quit)") != 1 {
		t.Fatalf("hint not shown exactly once:\n%s", out.String())
	}
	if len(eng.inputs) != 1 || eng.inputs[0] != "hi" {
		t.Fatalf("inputs %q", eng.inputs)
	}
}

func TestREPLReadErrorIsReturned(t *testing.T) {
	eng := newFakeEngine()
	var out bytes.Buffer
	boom := errors.New("tty gone")
	err := RunREPL(context.Background(), testOptions(eng, script().then(boom), &out))
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestREPLParentCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	err := RunREPL(ctx, testOptions(newFakeEngine(), script("hi"), &out))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if err := RunREPL(context.Background(), Options{}); err == nil {
		t.Fatal("nil engine accepted")
	}
}

func TestREPLPromptShowsMode(t *testing.T) {
	eng := newFakeEngine()
	r := script("/mode yolo", "/mode ask")
	var out bytes.Buffer
	if err := RunREPL(context.Background(), testOptions(eng, r, &out)); err != nil {
		t.Fatal(err)
	}
	want := []string{"> ", "yolo > ", "> "}
	if strings.Join(r.prompts, "|") != strings.Join(want, "|") {
		t.Fatalf("prompts %q want %q", r.prompts, want)
	}
}

func TestREPLLeadingSpaceSendsSlash(t *testing.T) {
	eng := newFakeEngine()
	runScript(t, eng, nil, " /usr/bin is missing")
	if len(eng.inputs) != 1 || eng.inputs[0] != "/usr/bin is missing" {
		t.Fatalf("inputs %q", eng.inputs)
	}
}

// End to end: the engine asks the terminal approver, which shares the
// REPL's reader; Ctrl-C at the approval prompt denies and cancels the run.
func TestREPLCtrlCAtApprovalCancelsRun(t *testing.T) {
	eng := newFakeEngine()
	r := script("edit it").then(core.ErrInterrupt)
	r.steps = append(r.steps, step{line: "after"})
	var out bytes.Buffer
	o := testOptions(eng, r, &out)
	approver := NewTermApprover(o)
	var decision core.Approval
	eng.run = func(ctx context.Context, input string, obs core.Observer) error {
		if input != "edit it" {
			return nil
		}
		call := tools.Call{ID: "c1", Name: "edit_file"}
		pv := tools.Preview{Risk: tools.RiskWrite, Summary: "edit a.go (+1 -0)", Detail: "@@ -1 +1,2 @@\n+x"}
		decision = approver.Approve(ctx, call, pv)
		obs.OnToolEnd(call, pv, tools.Result{Output: "cancelled", IsError: true})
		return ctx.Err()
	}
	if err := RunREPL(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if decision.Decision != core.Deny {
		t.Fatalf("decision %+v", decision)
	}
	want := "\n● edit_file edit a.go (+1 -0)\n  @@ -1 +1,2 @@\n  +x\n" +
		"Allow? [y]es  [a]lways for edit_file  [n]o  [v]iew  (or type instructions)\n" + // writes offer [v]iew (B2)
		"denied (run cancelled)\n" +
		"● edit_file edit a.go (+1 -0)\n  cancelled\n" +
		"cancelled\n"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("got:\n%q\nwant it to contain:\n%q", out.String(), want)
	}
	if len(eng.inputs) != 2 || eng.inputs[1] != "after" {
		t.Fatalf("REPL did not go on: %q", eng.inputs)
	}
}

func TestRunOnceSplitsOutput(t *testing.T) {
	eng := newFakeEngine()
	eng.run = func(ctx context.Context, input string, obs core.Observer) error {
		obs.OnStreamEvent(thinking("hmm"))
		obs.OnStreamEvent(text("Let me check."))
		obs.OnResponse(toolResp("Let me check.", "read_file"))
		call := tools.Call{ID: "c1", Name: "read_file"}
		pv := tools.Preview{Summary: "read go.mod"}
		obs.OnToolStart(call, pv)
		obs.OnToolEnd(call, pv, tools.Result{Output: "module thane\n"})
		obs.OnStreamEvent(text("The module is thane."))
		obs.OnResponse(endResp("The module is \x1b[1mthane."))
		eng.stats = core.Stats{Requests: 2, Usage: llm.Usage{InputTokens: 500, OutputTokens: 40}}
		return nil
	}
	var out, errOut bytes.Buffer
	o := testOptions(eng, nil, &out)
	o.Err = &errOut
	if err := RunOnce(context.Background(), o, "what module?"); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "The module is ^[[1mthane.\n"; got != want {
		t.Fatalf("stdout %q want %q", got, want)
	}
	wantErr := "thinking…\nLet me check.\n● read_file read go.mod\n  module thane\ntokens 500 in · 40 out\n"
	if got := errOut.String(); got != wantErr {
		t.Fatalf("stderr %q want %q", got, wantErr)
	}
	if eng.inputs[0] != "what module?" {
		t.Fatalf("inputs %q", eng.inputs)
	}
}

func TestRunOnceErrorsAndInterrupt(t *testing.T) {
	var out bytes.Buffer
	if err := RunOnce(context.Background(), testOptions(newFakeEngine(), nil, &out), "  "); err == nil {
		t.Fatal("empty prompt accepted")
	}
	if err := RunOnce(context.Background(), Options{}, "hi"); err == nil {
		t.Fatal("nil engine accepted")
	}

	boom := errors.New("boom")
	eng := newFakeEngine()
	eng.run = func(context.Context, string, core.Observer) error { return boom }
	if err := RunOnce(context.Background(), testOptions(eng, nil, &out), "hi"); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}

	sigs := make(chan os.Signal, 1)
	eng.run = func(ctx context.Context, _ string, _ core.Observer) error {
		sigs <- os.Interrupt
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("not cancelled")
		}
	}
	o := testOptions(eng, nil, &out)
	o.Interrupts = func() (<-chan os.Signal, func()) { return sigs, func() {} }
	if err := RunOnce(context.Background(), o, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestPlainReader(t *testing.T) {
	in := strings.NewReader("one\r\ntwo\n\nlast")
	r := newPlainReader(in, io.Discard)
	for _, want := range []string{"one", "two", "", "last"} {
		got, err := r.ReadLine("> ")
		if err != nil || got != want {
			t.Fatalf("got %q, %v want %q", got, err, want)
		}
	}
	if _, err := r.ReadLine("> "); err != io.EOF {
		t.Fatalf("got %v want EOF", err)
	}

	// Two readers on one stream never take each other's lines.
	in = strings.NewReader("a\nb\nc\n")
	r1, r2 := newPlainReader(in, io.Discard), newPlainReader(in, io.Discard)
	for i, rd := range []*plainReader{r1, r2, r1} {
		got, err := rd.ReadLine("")
		if want := string(rune('a' + i)); err != nil || got != want {
			t.Fatalf("read %d: got %q, %v want %q", i, got, err, want)
		}
	}

	// A line over the limit is discarded and reported; reading goes on.
	in = strings.NewReader(strings.Repeat("x", maxLineBytes+10) + "\nnext\n")
	r = newPlainReader(in, io.Discard)
	if _, err := r.ReadLine(""); !errors.Is(err, errLineTooLong) {
		t.Fatalf("got %v", err)
	}
	if got, err := r.ReadLine(""); err != nil || got != "next" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// With no Reader the REPL reads plain lines from In.
func TestREPLPlainInput(t *testing.T) {
	eng := newFakeEngine()
	var out bytes.Buffer
	o := testOptions(eng, nil, &out)
	o.In = strings.NewReader("first\n/exit\n")
	if err := RunREPL(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(eng.inputs) != 1 || eng.inputs[0] != "first" {
		t.Fatalf("inputs %q", eng.inputs)
	}
}

func TestREPLLongMultiLineError(t *testing.T) {
	eng := newFakeEngine()
	eng.run = func(context.Context, string, core.Observer) error {
		return errors.New("openai: HTTP 502: <html>\n" + strings.Repeat("x", 5000))
	}
	out := runScript(t, eng, func(o *Options) { o.Color = true; t.Setenv("NO_COLOR", "") }, "hi")
	want := red + "error: openai: HTTP 502: <html>" + reset + "\n" +
		red + strings.Repeat("x", maxErrorRunes-len("error: openai: HTTP 502: <html>\n")) + "…" + reset + "\n"
	if !strings.Contains(out, want) {
		t.Fatalf("got:\n%q", out)
	}
}

func TestShortPathAndIsTerminal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for in, want := range map[string]string{
		home:                 "~",
		home + "/src/thane":  "~/src/thane",
		home + "x/elsewhere": home + "x/elsewhere",
		"/work":              "/work",
	} {
		if got := shortPath(in); got != want {
			t.Errorf("shortPath(%q) = %q, want %q", in, got, want)
		}
	}
	f, err := os.CreateTemp(home, "in")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) || isTerminal(strings.NewReader("")) {
		t.Fatal("a file or a strings.Reader is not a terminal")
	}
}
