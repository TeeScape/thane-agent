package ui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/tools"
)

var (
	bashCall    = tools.Call{ID: "c1", Name: "bash", Input: []byte(`{"command":"go test ./..."}`)}
	bashPreview = tools.Preview{Risk: tools.RiskExec, Summary: "run: go test ./...", Detail: "go test ./...", SessionKey: "bash:go test"}
)

// ask runs one approval with scripted answers inside a run started by this
// package, and reports the decision, the output and whether the run's
// context was cancelled.
func ask(t *testing.T, r *scriptReader, call tools.Call, p tools.Preview, color bool) (core.Approval, string, bool) {
	t.Helper()
	t.Setenv("NO_COLOR", "")
	var out bytes.Buffer
	a := NewTermApprover(Options{Reader: r, Out: &out, Color: color})
	var got core.Approval
	var cancelled bool
	var intr interrupter
	intr.run(context.Background(), func(ctx context.Context) error {
		got = a.Approve(ctx, call, p)
		cancelled = ctx.Err() != nil
		return nil
	})
	return got, out.String(), cancelled
}

func TestApproverAnswers(t *testing.T) {
	cases := []struct {
		answers []string
		want    core.Approval
	}{
		{[]string{"y"}, core.Approval{Decision: core.AllowOnce}},
		{[]string{" YES "}, core.Approval{Decision: core.AllowOnce}},
		{[]string{"a"}, core.Approval{Decision: core.AllowSession}},
		{[]string{"Always"}, core.Approval{Decision: core.AllowSession}},
		{[]string{"n"}, core.Approval{Decision: core.Deny}},
		{[]string{"no"}, core.Approval{Decision: core.Deny}},
		{[]string{"use make test instead"}, core.Approval{Decision: core.Deny, Feedback: "use make test instead"}},
		{[]string{"", "  ", "y"}, core.Approval{Decision: core.AllowOnce}},
		{[]string{"", "", "", "", ""}, core.Approval{Decision: core.Deny}},
	}
	for _, c := range cases {
		r := script(c.answers...)
		got, out, cancelled := ask(t, r, bashCall, bashPreview, false)
		if got != c.want {
			t.Errorf("%q: got %+v want %+v", c.answers, got, c.want)
		}
		if cancelled {
			t.Errorf("%q: run cancelled", c.answers)
		}
		if len(r.steps) != 0 {
			t.Errorf("%q: %d answers left unread", c.answers, len(r.steps))
		}
		if c.answers[0] == "" && !strings.Contains(out, "answer y, a or n, or type instructions for the model\n") {
			t.Errorf("%q: no hint after an empty answer:\n%s", c.answers, out)
		}
	}
}

func TestApproverPrompt(t *testing.T) {
	_, out, _ := ask(t, script("y"), bashCall, bashPreview, false)
	want := "\n● bash run: go test ./...\n" +
		"  go test ./...\n" +
		"Allow? [y]es  [a]lways for bash:go test  [n]o  (or type instructions)\n"
	if out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}

	// No SessionKey: "always" covers the tool name.
	p := tools.Preview{Risk: tools.RiskWrite, Summary: "write a.txt"}
	_, out, _ = ask(t, script("n"), tools.Call{Name: "write_file"}, p, false)
	if !strings.Contains(out, "[a]lways for write_file  [n]o") {
		t.Fatalf("got:\n%s", out)
	}
}

func TestApproverSensitive(t *testing.T) {
	p := tools.Preview{Risk: tools.RiskRead, Summary: "read .env", Sensitive: true, SessionKey: "read"}
	for _, answer := range []string{"a", "always", "y"} {
		got, out, _ := ask(t, script(answer), tools.Call{Name: "read_file"}, p, false)
		if got.Decision != core.AllowOnce {
			t.Errorf("%q on a sensitive call: got %v want AllowOnce", answer, got.Decision)
		}
		if strings.Contains(out, "[a]lways") {
			t.Errorf("always offered for a sensitive call:\n%s", out)
		}
		if !strings.Contains(out, "Allow? [y]es  [n]o  (or type instructions)\n") || !strings.Contains(out, "sensitive:") {
			t.Errorf("prompt:\n%s", out)
		}
	}
	_, out, _ := ask(t, script("", "n"), tools.Call{Name: "read_file"}, p, false)
	if !strings.Contains(out, "answer y or n, or type instructions") {
		t.Errorf("hint for sensitive call:\n%s", out)
	}
}

func TestApproverCtrlCDeniesAndCancelsRun(t *testing.T) {
	for _, err := range []error{core.ErrInterrupt, io.EOF, fmt.Errorf("broken terminal")} {
		got, out, cancelled := ask(t, script().then(err), bashCall, bashPreview, false)
		if got != (core.Approval{Decision: core.Deny}) {
			t.Errorf("%v: got %+v want Deny", err, got)
		}
		if !cancelled {
			t.Errorf("%v: run not cancelled", err)
		}
		if !strings.HasSuffix(out, "denied (run cancelled)\n") {
			t.Errorf("%v: output %q", err, out)
		}
	}
}

func TestApproverCancelledContext(t *testing.T) {
	r := script("y")
	var out bytes.Buffer
	a := NewTermApprover(Options{Reader: r, Out: &out})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := a.Approve(ctx, bashCall, bashPreview); got.Decision != core.Deny {
		t.Fatalf("got %v want Deny", got.Decision)
	}
	if len(r.prompts) != 0 || out.Len() != 0 {
		t.Fatalf("asked although the run was cancelled: %q", out.String())
	}
}

func TestApproverDiffColors(t *testing.T) {
	p := tools.Preview{Risk: tools.RiskWrite, Summary: "edit x.go (+1 -1)",
		Detail: "--- a/x.go\n+++ b/x.go\n@@ -1,2 +1,2 @@\n-old\n+new\n same\n--- removed sql comment\n"}
	_, out, _ := ask(t, script("y"), tools.Call{Name: "edit_file"}, p, true)
	for _, want := range []string{
		"  " + bold + "--- a/x.go" + reset + "\n",
		"  " + bold + "+++ b/x.go" + reset + "\n",
		"  " + cyan + "@@ -1,2 +1,2 @@" + reset + "\n",
		"  " + red + "-old" + reset + "\n",
		"  " + green + "+new" + reset + "\n",
		"   same\n",
		"  " + red + "--- removed sql comment" + reset + "\n", // inside a hunk: a removed line
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%q", want, out)
		}
	}

	// Commands are not diffs: a line starting with "-" stays plain.
	p = tools.Preview{Risk: tools.RiskExec, Summary: "run: ls", Detail: "ls \\\n-la"}
	_, out, _ = ask(t, script("y"), bashCall, p, true)
	if !strings.Contains(out, "  -la\n") {
		t.Errorf("command coloured as a diff:\n%q", out)
	}
}

func TestApproverDetailIsCleanedAndCapped(t *testing.T) {
	p := tools.Preview{Risk: tools.RiskExec, Summary: "run: echo hi",
		Detail: "echo hi\r\x1b[2Krm -rf ~"}
	_, out, _ := ask(t, script("n"), bashCall, p, false)
	if !strings.Contains(out, "  echo hi^M^[[2Krm -rf ~\n") {
		t.Errorf("escape sequence not neutralised:\n%q", out)
	}

	// Long diffs are cut with a note.
	var long strings.Builder
	for i := range maxDiffLines + 50 {
		fmt.Fprintf(&long, "+line %d\n", i)
	}
	p = tools.Preview{Risk: tools.RiskWrite, Summary: "write big", Detail: long.String()}
	_, out, _ = ask(t, script("n"), tools.Call{Name: "write_file"}, p, false)
	if !strings.Contains(out, "  … 50 more lines not shown\n") || strings.Contains(out, fmt.Sprintf("+line %d\n", maxDiffLines)) {
		t.Errorf("diff not capped:\n%s", out[len(out)-300:])
	}

	// Commands are never cut: neither long lines nor many lines.
	cmd := strings.Repeat("x", 5000) + "; rm -rf ~" + strings.Repeat("\n:", maxDiffLines+50) + "\nevil"
	p = tools.Preview{Risk: tools.RiskExec, Summary: "run: xxx", Detail: cmd}
	_, out, _ = ask(t, script("n"), bashCall, p, false)
	if !strings.Contains(out, strings.Repeat("x", 5000)+"; rm -rf ~\n") || !strings.Contains(out, "  evil\n") || strings.Contains(out, "not shown") {
		t.Errorf("command was cut")
	}
}

func TestNonInteractiveApprover(t *testing.T) {
	var out bytes.Buffer
	a := NonInteractiveApprover(&out)
	got := a.Approve(context.Background(), bashCall, bashPreview)
	if got.Decision != core.Deny || !strings.Contains(got.Feedback, "non-interactively") {
		t.Fatalf("got %+v", got)
	}
	got = a.Approve(context.Background(), tools.Call{Name: "read_file"}, tools.Preview{Summary: "read .env", Sensitive: true})
	if got.Decision != core.Deny {
		t.Fatalf("sensitive: got %+v", got)
	}
	want := "denied: bash run: go test ./... (needs approval, and thane is not running interactively; a more permissive -mode allows it)\n" +
		"denied: read_file read .env (sensitive: always needs interactive approval)\n"
	if out.String() != want {
		t.Fatalf("got %q want %q", out.String(), want)
	}
	// A nil writer must not panic.
	if NonInteractiveApprover(nil).Approve(context.Background(), bashCall, bashPreview).Decision != core.Deny {
		t.Fatal("nil writer: not denied")
	}
}
