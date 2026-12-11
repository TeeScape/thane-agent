package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	maxDiffLines = 400 // lines of a diff shown in a prompt (commands: all)
	maxAsks      = 5   // empty answers before giving up (deny)
	// longDetailRows: a detail taller than this many rows (estimated at 80
	// columns) can push the summary at the top of the prompt off the
	// screen, so the summary is repeated just above the choices.
	longDetailRows = 10
	maxKeyRunes    = 100 // runes of the "[a]lways for <key>" scope shown
	// Padding in a command is shown as a count (see command): a run of more
	// than maxBlankRun blank characters within a line, or minBlankLines or
	// more blank lines in a row.
	maxBlankRun   = 40
	minBlankLines = 3
)

// NoHistoryReader is an optional interface of a core.LineReader: it reads a
// line that is neither recorded in nor recalled from the input history.
// The approval prompt uses it when its reader has it, so answers ("y",
// "a", denial instructions) stay out of the history and ↑ at the prompt
// cannot submit an old message as an answer. Wrappers of a reader that has
// it should forward it.
type NoHistoryReader interface {
	ReadLineNoHistory(prompt string) (string, error)
}

// cancelKey is the context key under which a run started by this package
// stores its cancel function, so the approval prompt can stop the whole
// run when the user presses Ctrl-C there.
type cancelKey struct{}

func withRunCancel(ctx context.Context, cancel context.CancelFunc) context.Context {
	return context.WithValue(ctx, cancelKey{}, cancel)
}

// cancelRun cancels the run ctx belongs to, if this package started it.
func cancelRun(ctx context.Context) {
	if cancel, ok := ctx.Value(cancelKey{}).(context.CancelFunc); ok {
		cancel()
	}
}

// termApprover asks on the terminal.
type termApprover struct {
	read func(prompt string) (string, error) // reads one answer
	out  io.Writer
	st   styles
}

// NewTermApprover returns the interactive approver. It reads answers with
// o.Reader (or a plain reader on o.In) and writes prompts to o.Out. When
// the reader implements NoHistoryReader, answers are read without history.
//
// Answers: y/yes allows once; a/always allows calls with the same
// SessionKey for the rest of the session (not offered, and treated as
// once, for sensitive calls); n/no denies; v/view shows the call in full
// (the whole diff and every argument, e.g. a new file's whole content) and
// asks again; any other text denies and is passed to the model as
// instructions. Ctrl-C or end of input denies and cancels the run.
func NewTermApprover(o Options) core.Approver {
	o = withDefaults(o)
	r := readerFor(o)
	read := r.ReadLine
	if nh, ok := r.(NoHistoryReader); ok {
		read = nh.ReadLineNoHistory
	}
	return &termApprover{read: read, out: o.Out, st: styles{on: colorEnabled(o)}}
}

// Approve implements core.Approver.
func (a *termApprover) Approve(ctx context.Context, call tools.Call, p tools.Preview) core.Approval {
	deny := core.Approval{Decision: core.Deny}
	if ctx.Err() != nil {
		return deny
	}
	io.WriteString(a.out, a.prompt(call, p))
	for asks := 0; asks < maxAsks; {
		line, err := a.read("> ")
		// The reader cannot be interrupted by ctx; if the run was cancelled
		// while we waited (SIGINT), the answer no longer matters.
		if err != nil || ctx.Err() != nil {
			// Ctrl-C, end of input or a cancelled run: nobody can answer
			// the next prompt either, so stop the whole run.
			cancelRun(ctx)
			io.WriteString(a.out, a.st.red("denied")+a.st.dim(" (run cancelled)")+"\n")
			return deny
		}
		answer := strings.TrimSpace(line)
		switch strings.ToLower(answer) {
		case "":
			asks++
			io.WriteString(a.out, a.st.dim(a.hint(p))+"\n")
			continue
		case "v", "view":
			// Show everything, then read the next answer the same way, so
			// Ctrl-C or end of input after viewing still denies and cancels.
			io.WriteString(a.out, a.view(call, p))
			continue
		case "y", "yes":
			return core.Approval{Decision: core.AllowOnce}
		case "a", "always":
			if p.Sensitive {
				io.WriteString(a.out, a.st.dim("sensitive actions are never remembered: allowed once")+"\n")
				return core.Approval{Decision: core.AllowOnce}
			}
			return core.Approval{Decision: core.AllowSession}
		case "n", "no":
			return deny
		}
		return core.Approval{Decision: core.Deny, Feedback: answer}
	}
	return deny
}

// hint answers an empty reply.
func (a *termApprover) hint(p tools.Preview) string {
	choices := "y, a or n"
	switch {
	case p.Sensitive && canView(p):
		choices = "y, n or v (view all)"
	case p.Sensitive:
		choices = "y or n"
	case canView(p):
		choices = "y, a, n or v (view all)"
	}
	return "answer " + choices + ", or type instructions for the model"
}

// canView reports whether "[v]iew" is offered: for writes, whose preview
// may show only part of the content (the first lines of a new file, or no
// diff at all when it is too large), and for diffs cut at maxDiffLines.
// A command's detail is always shown in full, so there is nothing more to
// see. The answer v is accepted for every call.
func canView(p tools.Preview) bool {
	return p.Risk == tools.RiskWrite || diffCut(p)
}

// diffCut reports whether the prompt shows only the first maxDiffLines
// lines of p's diff.
func diffCut(p tools.Preview) bool {
	return p.Risk != tools.RiskExec && p.Detail != "" &&
		strings.Count(strings.TrimRight(p.Detail, "\n"), "\n") >= maxDiffLines
}

// prompt renders the approval block: a blank line, the tool and summary,
// the detail (a coloured diff, or the command), a warning for sensitive
// calls and the choices. When the detail is tall, the summary is repeated
// right above the choices, so the line the user answers always shows what
// runs (padding a command with blank space or lines cannot push its start
// out of view; padding elsewhere in a command is shown as a count, see
// command).
func (a *termApprover) prompt(call tools.Call, p tools.Preview) string {
	var b strings.Builder
	b.WriteString("\n" + a.headline(call, p, 0) + "\n")
	rows := 0
	if p.Detail != "" {
		rows = a.detail(&b, p, maxDiffLines)
	}
	if p.Sensitive {
		b.WriteString("  " + a.st.yellow("sensitive: always asked, never remembered; content may reach the model provider") + "\n")
	}
	if rows > longDetailRows {
		if p.Risk == tools.RiskExec {
			// The summary shows only the start of the command; what follows
			// can be anywhere in the rows above.
			b.WriteString("  " + a.st.dim("(long command: scroll up to read all of it)") + "\n")
		}
		b.WriteString(a.headline(call, p, summaryMax) + "\n")
	}
	b.WriteString(a.choices(call, p))
	return b.String()
}

// headline is "● <tool> <summary>", the summary red for sensitive calls
// (it then starts with a label such as "DANGEROUS:" or "SECRETS:") and
// clipped to max runes when max > 0.
func (a *termApprover) headline(call tools.Call, p tools.Preview, max int) string {
	s := a.st.yellow("●") + " " + a.st.bold(clean(call.Name))
	sum := oneLine(clean(p.Summary))
	if max > 0 {
		sum = clip(sum, max)
	}
	if sum != "" {
		if p.Sensitive {
			sum = a.st.red(sum) // e.g. "DANGEROUS: ..." or "SECRETS: ..."
		}
		s += " " + sum
	}
	return s
}

// choices is the "Allow? ..." line.
func (a *termApprover) choices(call tools.Call, p tools.Preview) string {
	var b strings.Builder
	b.WriteString("Allow? " + a.st.bold("[y]") + "es  ")
	if !p.Sensitive {
		key := p.SessionKey
		if key == "" {
			key = call.Name
		}
		// An exact-command key can be as long as the command itself.
		b.WriteString(a.st.bold("[a]") + "lways for " + clip(clean(oneLine(key)), maxKeyRunes) + "  ")
	}
	b.WriteString(a.st.bold("[n]") + "o  ")
	if canView(p) {
		b.WriteString(a.st.bold("[v]") + "iew  ")
	}
	b.WriteString(a.st.dim("(or type instructions)") + "\n")
	return b.String()
}

// detail writes p.Detail indented and returns about how many rows it takes
// on an 80-column terminal. A command is shown in full (see command), so
// nothing can hide past a cut (long lines wrap on the terminal). Other
// details are coloured as a unified diff (+ green, - red, @@ cyan, file
// headers bold) and, when limit > 0, cut after limit lines with a note.
func (a *termApprover) detail(b *strings.Builder, p tools.Preview, limit int) (rows int) {
	lines := strings.Split(strings.TrimRight(clean(p.Detail), "\n"), "\n")
	if p.Risk == tools.RiskExec {
		return a.command(b, lines)
	}
	inHunk := false // "---"/"+++" are file headers only before the first hunk
	for i, l := range lines {
		if limit > 0 && i == limit {
			b.WriteString("  " + a.st.dim(fmt.Sprintf("… %d more lines not shown", len(lines)-i)) + "\n")
			rows++
			break
		}
		rows += displayRows(l)
		switch {
		case strings.HasPrefix(l, "@@"):
			inHunk = true
			l = a.st.cyan(l)
		case !inHunk && (strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---")):
			l = a.st.bold(l)
		case strings.HasPrefix(l, "+"):
			l = a.st.green(l)
		case strings.HasPrefix(l, "-"):
			l = a.st.red(l)
		}
		b.WriteString("  " + l + "\n")
	}
	return rows
}

// command writes the (cleaned) lines of a command as they are, except for
// padding, which is shown as a dim count such as "⟨6000 spaces⟩" or "⟨80
// blank lines⟩": a run of more than maxBlankRun blank characters within a
// line, and minBlankLines or more blank lines in a row. Without this, a
// command padded after its first 100 characters (all the summary shows) or
// after its first line could wrap its dangerous part out of view, leaving
// only harmless-looking text next to the choices. Padding in a comment
// can use any character that shows as blank, so isBlank goes beyond ASCII
// spaces. It returns about how many rows the command takes.
func (a *termApprover) command(b *strings.Builder, lines []string) (rows int) {
	for i := 0; i < len(lines); i++ {
		n := 0
		for i+n < len(lines) && isBlankLine(lines[i+n]) {
			n++
		}
		if n >= minBlankLines {
			b.WriteString("  " + a.st.dim(fmt.Sprintf("⟨%d blank lines⟩", n)) + "\n")
			rows++
			i += n - 1
			continue
		}
		plain, styled := a.squeeze(lines[i])
		rows += displayRows(plain)
		b.WriteString("  " + styled + "\n")
	}
	return rows
}

// squeeze replaces each run of more than maxBlankRun blank characters in l
// with a count. It returns the line as plain text (to measure it) and
// styled (to print it).
func (a *termApprover) squeeze(l string) (plain, styled string) {
	rs := []rune(l)
	var p, s strings.Builder
	for i := 0; i < len(rs); {
		j := i
		for j < len(rs) && isBlank(rs[j]) {
			j++
		}
		if j-i > maxBlankRun {
			m := fmt.Sprintf("⟨%d %s⟩", j-i, blankKind(rs[i:j]))
			p.WriteString(m)
			s.WriteString(a.st.dim(m))
			i = j
			continue
		}
		if j == i {
			j++ // one visible rune
		}
		p.WriteString(string(rs[i:j]))
		s.WriteString(string(rs[i:j]))
		i = j
	}
	return p.String(), s.String()
}

// isBlank reports whether r shows as empty space or as nothing at all:
// whitespace of every kind (tab, NBSP, ideographic space, ...), format
// characters (U+200B and the like), variation selectors, and the filler
// characters that render blank (braille blank, Hangul fillers).
func isBlank(r rune) bool {
	switch r {
	case '\n':
		return false
	case '⠀', 'ᅟ', 'ᅠ', 'ㅤ', 'ﾠ', '᠎':
		return true
	}
	return unicode.IsSpace(r) || unicode.In(r, unicode.Cf, unicode.Variation_Selector)
}

// isBlankLine reports whether l shows as an empty line.
func isBlankLine(l string) bool {
	for _, r := range l {
		if !isBlank(r) {
			return false
		}
	}
	return true
}

// blankKind names a run of blank characters for its count.
func blankKind(run []rune) string {
	kind := "spaces"
	if run[0] == '\t' {
		kind = "tabs"
	}
	for _, r := range run {
		if r != run[0] || (r != ' ' && r != '\t') {
			return "blank characters"
		}
	}
	return kind
}

// displayRows estimates the terminal rows an indented detail line takes at
// 80 columns (a tab counts as 8 columns, every other rune as one).
func displayRows(l string) int {
	cols := 2 + utf8.RuneCountInString(l) + 7*strings.Count(l, "\t")
	return (cols + 79) / 80
}

// view renders the answer v: the whole detail when the prompt cut it, then
// every argument of the call in full, in the order the model sent them (for
// write_file the complete new content, for edit_file the exact old and new
// text), so content the tool's preview leaves out (the first lines of a new
// file only, "diff too large to show") can be read before deciding. Text
// goes through clean like the rest of the prompt. It ends with the summary
// and the choices again.
func (a *termApprover) view(call tools.Call, p tools.Preview) string {
	var b strings.Builder
	b.WriteString("\n")
	if diffCut(p) {
		b.WriteString(a.st.bold("whole diff:") + "\n")
		a.detail(&b, p, 0)
	}
	b.WriteString(a.st.bold("arguments of "+clean(call.Name)+":") + "\n")
	a.arguments(&b, call.Input)
	b.WriteString(a.headline(call, p, summaryMax) + "\n")
	b.WriteString(a.choices(call, p))
	return b.String()
}

// maxInlineArg is the longest one-line string argument shown after its
// name; longer or multi-line strings get numbered lines.
const maxInlineArg = 200

// arguments writes each argument of a JSON object input in full. A key that
// appears more than once (in any letter case) is marked, since only the
// last value counts when the tool decodes it.
func (a *termApprover) arguments(b *strings.Builder, input json.RawMessage) {
	if t := strings.TrimSpace(string(input)); t == "" || t == "null" || t == "{}" {
		b.WriteString("  " + a.st.dim("(none)") + "\n")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		a.argument(b, "input", string(input), false) // not an object: as it is
		return
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			break
		}
		name := key
		if fk := jsonFold(key); seen[fk] {
			name += " (repeated; the last one is used)"
		} else {
			seen[fk] = true
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			a.argument(b, name, s, true)
		} else {
			a.argument(b, name, string(raw), false) // number, boolean, object, array: as JSON
		}
	}
}

// jsonFold folds an object key exactly as encoding/json does when it
// matches keys to struct fields (encoding/json/fold.go): ASCII letters are
// upper-cased, any other rune becomes the smallest rune of its case-folding
// orbit. Keys with the same fold set the same field of a tool's input, the
// last one winning. tools.FoldName is not the same relation: it also
// lower-cases that rune, which joins "İ" (U+0130) with "i" where the
// decoder keeps them apart. Marking "new_strİng" as a repeat of
// "new_string" would claim its value is used when the tool ignores it.
func jsonFold(key string) string {
	var b strings.Builder
	for _, r := range key {
		if r < utf8.RuneSelf {
			if 'a' <= r && r <= 'z' {
				r -= 'a' - 'A'
			}
		} else {
			for {
				f := unicode.SimpleFold(r)
				if f <= r {
					r = f
					break
				}
				r = f
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

// argument writes one argument: short text after its name, anything longer
// or with line breaks as numbered lines below it.
func (a *termApprover) argument(b *strings.Builder, name, value string, isString bool) {
	name = clean(oneLine(name))
	v := clean(value)
	switch {
	case isString && v == "":
		b.WriteString("  " + name + ": " + a.st.dim("(empty)") + "\n")
		return
	case !strings.Contains(v, "\n") && utf8.RuneCountInString(v) <= maxInlineArg:
		b.WriteString("  " + name + ": " + v + "\n")
		return
	}
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	b.WriteString(fmt.Sprintf("  %s (%d lines):\n", name, len(lines)))
	for i, l := range lines {
		b.WriteString("  " + a.st.dim(fmt.Sprintf("%5d", i+1)) + "  " + l + "\n")
	}
}

// nonInteractive denies everything (one-shot mode: nobody can answer).
type nonInteractive struct{ w io.Writer }

// NonInteractiveApprover returns an approver for -p mode. It denies every
// call that needs approval, writes a line to w saying what was denied and
// why, and tells the model it cannot be approved in this mode.
func NonInteractiveApprover(w io.Writer) core.Approver {
	if w == nil {
		w = io.Discard
	}
	return nonInteractive{w: w}
}

// Approve implements core.Approver.
func (n nonInteractive) Approve(_ context.Context, call tools.Call, p tools.Preview) core.Approval {
	why := "needs approval, and thane is not running interactively; a more permissive -mode allows it"
	if p.Sensitive {
		why = "sensitive: always needs interactive approval"
	}
	what := clean(call.Name)
	if s := clip(oneLine(clean(p.Summary)), summaryMax); s != "" {
		what += " " + s
	}
	fmt.Fprintf(n.w, "denied: %s (%s)\n", what, why)
	return core.Approval{
		Decision: core.Deny,
		Feedback: "thane is running non-interactively, so nobody can approve this action. " +
			"Do not retry it; finish without it or tell the user what to run.",
	}
}
