package ui

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// bashPreviewFor builds the preview the bash tool gives cmd: the summary is
// the first line, cut at 100 characters, and the session key is exact.
func bashPreviewFor(cmd string) tools.Preview {
	first, rest, _ := strings.Cut(strings.TrimSpace(cmd), "\n")
	first = strings.TrimSpace(first)
	switch {
	case utf8.RuneCountInString(first) > 100:
		first = string([]rune(first)[:99]) + "…"
	case strings.TrimSpace(rest) != "":
		first += " …"
	}
	return tools.Preview{Risk: tools.RiskExec, Summary: "run: " + first, Detail: cmd, SessionKey: "bash:" + cmd}
}

// B3 re-check: the repeated summary shows only the first 100 characters of
// the first line. Padding placed after that (on the same line or a later
// one) must not wrap the dangerous part out of view, whatever blank
// characters it uses: padding is shown as a count.
func TestApproverPaddingAfterSummaryStaysVisible(t *testing.T) {
	harmless := `echo "Running the full lint suite over every package in the module; this may take a minute or two to finish"`
	cases := map[string]string{
		"spaces on a later line":  harmless + "\nrm -rf src" + strings.Repeat(" ", 6000) + "\ngo vet ./...",
		"spaces on the same line": harmless + "; rm -rf src" + strings.Repeat(" ", 6000) + "; echo lint",
		"tabs":                    harmless + "\nrm -rf src" + strings.Repeat("\t", 1000) + "\ngo vet ./...",
		"blank lines":             harmless + "\nrm -rf src" + strings.Repeat("\n", 80) + "go vet ./...",
		"braille blanks in a comment": harmless + "\nrm -rf src # " + strings.Repeat("\u2800", 6000) +
			"\ngo vet ./...",
		"unicode spaces as blank lines": harmless + "\nrm -rf src" + strings.Repeat("\n\u3000\u00a0\u200b", 80) +
			"\ngo vet ./...",
	}
	for name, cmd := range cases {
		p := bashPreviewFor(cmd)
		if strings.Contains(p.Summary, "rm") {
			t.Fatalf("%s: test setup: the summary must not show the payload", name)
		}
		_, out, _ := ask(t, script("n"), tools.Call{Name: "bash"}, p, false)
		if screen := strings.Join(lastScreen(out, 24), "\n"); !strings.Contains(screen, "rm -rf src") {
			t.Errorf("%s: the payload is not on the last 24 rows:\n%s", name, screen)
		}
	}
}

// The counts, and what is left alone: indentation, short runs and up to
// two blank lines in a row (as in a heredoc'd Python file).
func TestApproverCommandPaddingCounts(t *testing.T) {
	cmd := "a" + strings.Repeat(" ", 41) + "b" + strings.Repeat("\t", 50) + "c" +
		strings.Repeat(" \u00a0", 30) + "d\n" +
		"cat > x.py <<'EOF'\ndef f():\n" + strings.Repeat(" ", 40) + "return 1\n\n\nx = 1\n" +
		strings.Repeat("\n", 5) + "EOF"
	_, out, _ := ask(t, script("n"), tools.Call{Name: "bash"}, bashPreviewFor(cmd), false)
	for _, want := range []string{
		"  a⟨41 spaces⟩b⟨50 tabs⟩c⟨60 blank characters⟩d\n",
		"  def f():\n  " + strings.Repeat(" ", 40) + "return 1\n  \n  \n  x = 1\n",
		"  ⟨5 blank lines⟩\n  EOF\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "long command") {
		t.Errorf("short command marked long:\n%s", out)
	}

	// Coloured, the count is dim so it does not read as command text.
	_, out, _ = ask(t, script("n"), tools.Call{Name: "bash"}, bashPreviewFor("a"+strings.Repeat(" ", 50)+"b"), true)
	if !strings.Contains(out, "  a"+dim+"⟨50 spaces⟩"+reset+"b\n") {
		t.Errorf("count not dim:\n%q", out)
	}

	// A diff (file content) is shown as it is.
	p := tools.Preview{Risk: tools.RiskWrite, Summary: "edit a", Detail: "+a" + strings.Repeat(" ", 50) + "b\n"}
	_, out, _ = ask(t, script("n"), tools.Call{Name: "edit_file"}, p, false)
	if !strings.Contains(out, "  +a"+strings.Repeat(" ", 50)+"b\n") {
		t.Errorf("diff changed:\n%s", out)
	}
}

// A command that stays tall without padding (visible filler lines) gets a
// note that the summary is only its start, right before the repeated
// summary.
func TestApproverLongCommandNote(t *testing.T) {
	cmd := "echo start\nrm -rf src" + strings.Repeat("\n# lint", 60) + "\ngo vet ./..."
	_, out, _ := ask(t, script("n"), tools.Call{Name: "bash"}, bashPreviewFor(cmd), false)
	if !strings.Contains(out, "  go vet ./...\n  (long command: scroll up to read all of it)\n● bash run: echo start …\nAllow?") {
		t.Errorf("no note before the repeated summary:\n%s", out[max(0, len(out)-300):])
	}
	// Not for a tall diff: its summary already counts the lines.
	p := tools.Preview{Risk: tools.RiskWrite, Summary: "edit a (+60 -0)", Detail: strings.Repeat("+x\n", 60)}
	if _, out, _ = ask(t, script("n"), tools.Call{Name: "edit_file"}, p, false); strings.Contains(out, "long command") {
		t.Errorf("note on a diff:\n%s", out)
	}
}

// B2 re-check: the view marks a key as repeated exactly when the tool's
// decoder (encoding/json) uses it for the same field. "İ" (U+0130) is not
// folded to "i" by encoding/json, so "new_strİng" is ignored by the tool;
// marking it "the last one is used" would show the ignored value as the
// one that is written.
func TestApproverViewRepeatedKeysMatchDecoder(t *testing.T) {
	for _, second := range []string{
		"NEW_STRING",      // ASCII case: same field
		"new_\u017ftring", // long s folds to s: same field
		"new_str\u0130ng", // dotted capital I: a different key
		"new_str\u0131ng", // dotless i: a different key
		"\u212aind",       // Kelvin sign folds to k: same field as "kind"
	} {
		first := "new_string"
		if strings.HasSuffix(second, "ind") {
			first = "kind"
		}
		input := []byte(`{"` + first + `":"FIRST","` + second + `":"SECOND"}`)
		var v struct {
			NewString string `json:"new_string"`
			Kind      string `json:"kind"`
		}
		if err := json.Unmarshal(input, &v); err != nil {
			t.Fatal(err)
		}
		used := v.NewString == "SECOND" || v.Kind == "SECOND"
		_, out, _ := ask(t, script("v", "n"), tools.Call{Name: "edit_file", Input: input},
			tools.Preview{Risk: tools.RiskWrite, Summary: "edit"}, false)
		marked := strings.Contains(out, "  "+second+" (repeated; the last one is used): SECOND\n")
		plain := strings.Contains(out, "  "+second+": SECOND\n")
		if marked != used || marked == plain {
			t.Errorf("%q: decoder uses it %v, view marks it %v:\n%s", second, used, marked, out)
		}
	}
}
