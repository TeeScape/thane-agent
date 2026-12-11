// Package shell implements the bash tool: one shell command per call, run
// in the workspace root in its own session and process group, with a
// timeout, combined and capped output, and a best-effort classifier that
// marks dangerous or secret-touching commands so they always need approval.
package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	fallbackTimeout = 120 * time.Second // when New is given a non-positive default
	maxTimeout      = 600 * time.Second // cap for timeout_sec
)

type bashTool struct {
	ws             *tools.Workspace
	defaultTimeout time.Duration
}

// New returns the bash tool. Commands run in ws.Root. defaultTimeout applies
// when the model gives no timeout_sec (non-positive means 120 s; it is
// capped at 600 s).
func New(ws *tools.Workspace, defaultTimeout time.Duration) tools.Tool {
	if defaultTimeout <= 0 {
		defaultTimeout = fallbackTimeout
	}
	if defaultTimeout > maxTimeout {
		defaultTimeout = maxTimeout
	}
	return &bashTool{ws: ws, defaultTimeout: defaultTimeout}
}

// input is the tool's argument object. TimeoutSec is a float so that a
// model sending 30.0 is not rejected.
type input struct {
	Command    string  `json:"command"`
	TimeoutSec float64 `json:"timeout_sec"`
}

func (t *bashTool) Spec() llm.ToolSpec {
	secs := int(t.defaultTimeout / time.Second)
	return llm.ToolSpec{
		Name: "bash",
		Description: "Run a shell command with bash -c in the workspace root and return its combined " +
			"stdout and stderr followed by the exit code. Every call starts a fresh shell: cd and " +
			"variables do not carry over. stdin is empty and there is no terminal, so interactive " +
			"programs fail: pass flags such as -y or --no-edit instead. Long output is cut in the " +
			"middle. To leave a process running in the background, redirect its output " +
			"(cmd > file.log 2>&1 &); background processes still writing to the output are stopped " +
			"when the command ends. Prefer the file tools for reading, searching and editing files.",
		Parameters: tools.Schema(map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "The command to run.",
			},
			"timeout_sec": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("Timeout in seconds (default %d, max %d).", secs, int(maxTimeout/time.Second)),
			},
		}, "command"),
	}
}

// parse decodes and validates the arguments.
func parse(raw json.RawMessage) (input, error) {
	var in input
	if err := tools.Decode(raw, &in); err != nil {
		return in, err
	}
	if err := checkCommand(in.Command); err != nil {
		return in, err
	}
	if in.TimeoutSec < 0 {
		return in, errors.New("timeout_sec must not be negative")
	}
	return in, nil
}

// checkCommand rejects commands the approval prompt could not show
// faithfully: invalid UTF-8, control characters (an escape sequence can
// rewrite the terminal, a carriage return can hide the start of a line) and
// Unicode bidirectional controls (they can reorder what the user sees).
// A command that really needs such a byte can produce it with printf or
// $'\e'.
func checkCommand(c string) error {
	if strings.TrimSpace(c) == "" {
		return errors.New("command is empty")
	}
	if !utf8.ValidString(c) {
		return errors.New("command is not valid UTF-8")
	}
	for _, r := range c {
		if r == '\n' || r == '\t' {
			continue
		}
		if r < 0x20 || (r >= 0x7f && r < 0xa0) || unicode.Is(unicode.Bidi_Control, r) {
			return fmt.Errorf("command contains the invisible character U+%04X, which would be hidden "+
				"in the approval prompt; produce it with printf or $'\\x..' escapes instead", r)
		}
	}
	return nil
}

// timeout picks the effective timeout for a call.
func (t *bashTool) timeout(sec float64) time.Duration {
	switch {
	case sec <= 0:
		return t.defaultTimeout
	case sec >= maxTimeout.Seconds():
		return maxTimeout
	}
	d := time.Duration(sec * float64(time.Second))
	if d < time.Second {
		d = time.Second
	}
	return d
}

func (t *bashTool) Preview(ctx context.Context, raw json.RawMessage) (tools.Preview, error) {
	in, err := parse(raw)
	if err != nil {
		return tools.Preview{}, err
	}
	p := tools.Preview{
		Risk:       tools.RiskExec,
		Summary:    "run: " + summary(in.Command),
		Detail:     in.Command,
		SessionKey: sessionKey(in.Command),
	}
	if label, reason := assess(in.Command, t.ws); label != "" {
		p.Sensitive = true
		p.Summary = label + ": " + p.Summary
		p.Detail += "\n# thane: " + reason
	}
	return p, nil
}

// summary is the first line of the command, at most 100 characters, with
// "…" when something was left out.
func summary(command string) string {
	first, rest, _ := strings.Cut(strings.TrimSpace(command), "\n")
	first = strings.TrimSpace(first)
	if utf8.RuneCountInString(first) > 100 {
		return string([]rune(first)[:99]) + "…"
	}
	if strings.TrimSpace(rest) != "" {
		first += " …"
	}
	return first
}

func (t *bashTool) Run(ctx context.Context, raw json.RawMessage) tools.Result {
	in, err := parse(raw)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if t.ws == nil || t.ws.Root == "" {
		return tools.Errorf("bash: no workspace configured")
	}
	timeout := t.timeout(in.TimeoutSec)
	o, err := execute(ctx, t.ws.Root, in.Command, timeout)
	if err != nil {
		return tools.Errorf("could not start the command: %v", err)
	}
	return o.result(timeout)
}

// result turns an outcome into what the model sees: the output, then
// bracketed status lines.
func (o outcome) result(timeout time.Duration) tools.Result {
	var status []string
	isErr := false
	switch {
	case o.timedOut:
		status = append(status, fmt.Sprintf("[timed out after %s]", formatDuration(timeout)))
		isErr = true
	case o.cancelled:
		status = append(status, "[cancelled]")
		isErr = true
	case o.signal != "":
		status = append(status, "[killed by signal "+o.signal+"]")
		isErr = true
	default:
		status = append(status, fmt.Sprintf("[exit code %d]", o.exitCode))
		isErr = o.exitCode != 0
	}
	if o.stray {
		status = append(status, "[background processes still writing to the output were stopped; "+
			"redirect their output to a file to keep them running]")
	}
	trailer := strings.Join(status, "\n")

	body := strings.ToValidUTF8(o.output, "\uFFFD")
	if body == "" {
		body = "(no output)"
	}
	// Leave room for the status lines inside the model's output budget.
	body = tools.Truncate(body, tools.MaxOutput-len(trailer)-100)
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return tools.Result{Output: body + trailer, IsError: isErr}
}

func formatDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}
