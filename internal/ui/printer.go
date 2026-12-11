package ui

import (
	"fmt"
	"strings"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	resultLines = 4   // lines of tool output shown after a tool line
	resultWidth = 200 // runes per shown output line
	summaryMax  = 200 // runes of a tool summary on a tool line
)

// printer shows what the agent does. It implements core.Observer; all its
// methods run on the goroutine that runs the engine.
type printer struct {
	st           styles
	ans          *lineOut // answer text
	act          *lineOut // activity: tool lines, notes, status (may be ans)
	md           markdown // renders streamed answer text
	answerOnly   bool     // one-shot mode: print each response's text when complete
	showThinking bool
	thinking     bool   // streamed thinking text is open on act
	noted        bool   // the "thinking…" note was printed for this response
	started      bool   // OnToolStart printed the tool line of call startedID
	startedID    string // (IDs may be empty, hence the separate flag)
}

// NewPrinter returns the REPL's observer: answer text streams to o.Out
// with light Markdown styling, and tool activity goes there too.
func NewPrinter(o Options) core.Observer {
	return newPrinter(withDefaults(o), false)
}

// newPrinter builds a printer. With answerOnly (one-shot mode) the text of
// a response that ends the turn goes to o.Out as plain text once the
// response is complete, and everything else (tool activity, intermediate
// text, notes) goes to o.Err.
func newPrinter(o Options, answerOnly bool) *printer {
	st := styles{on: colorEnabled(o)}
	ans := &lineOut{w: o.Out}
	act := ans
	if answerOnly {
		act = &lineOut{w: o.Err}
	}
	return &printer{
		st:           st,
		ans:          ans,
		act:          act,
		md:           markdown{out: ans, st: st},
		answerOnly:   answerOnly,
		showThinking: o.ShowThinking,
	}
}

// OnStreamEvent implements core.Observer.
func (p *printer) OnStreamEvent(e llm.Event) {
	switch e.Type {
	case llm.EventTextDelta:
		if p.answerOnly {
			return // printed whole by OnResponse
		}
		p.endThinking()
		p.md.Write(e.Text)
	case llm.EventThinkingDelta:
		p.thinkingDelta(e.Text)
	case llm.EventToolCallStart:
		p.breakText()
	case llm.EventInfo:
		p.note(e.Text)
	}
}

// thinkingDelta shows reasoning text dim, or a single dim "thinking…" line
// per response when ShowThinking is off.
func (p *printer) thinkingDelta(text string) {
	if !p.showThinking {
		if !p.noted {
			p.breakText()
			p.act.line(p.st.dim("thinking…"))
			p.noted = true
		}
		return
	}
	if !p.thinking {
		p.breakText()
		p.thinking = true
	}
	for i, l := range strings.Split(clean(text), "\n") {
		if i > 0 {
			p.act.write("\n")
		}
		p.act.write(p.st.dim(l))
	}
}

func (p *printer) endThinking() {
	if p.thinking {
		p.act.endLine()
		p.thinking = false
	}
}

// breakText ends any open text or thinking line before other output.
func (p *printer) breakText() {
	p.md.Flush()
	p.ans.endLine()
	p.endThinking()
}

// note prints a dim status line (adapter or agent info).
func (p *printer) note(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	p.breakText()
	for _, l := range strings.Split(strings.TrimRight(clean(text), "\n"), "\n") {
		p.act.line(p.st.dim(l))
	}
}

// OnResponse implements core.Observer.
func (p *printer) OnResponse(resp *llm.Response) {
	if p.answerOnly && resp != nil {
		if text := strings.TrimRight(clean(resp.Message.Text()), "\n"); text != "" {
			w := p.ans
			if resp.StopReason == llm.StopToolUse || len(resp.Message.ToolCalls()) > 0 {
				w = p.act // commentary before tool calls is not the answer
			}
			w.line(text)
		}
	}
	p.finish()
}

// finish ends open lines and per-response state (end of a response or run).
func (p *printer) finish() {
	p.md.Reset()
	p.breakText()
	p.noted = false
}

// OnToolStart implements core.Observer.
func (p *printer) OnToolStart(call tools.Call, pv tools.Preview) {
	p.breakText()
	p.toolLine(call, pv, p.st.green)
	p.started, p.startedID = true, call.ID
}

// OnToolEnd implements core.Observer. Denied, refused and invalid calls
// never got an OnToolStart, so their tool line is printed here.
func (p *printer) OnToolEnd(call tools.Call, pv tools.Preview, r tools.Result) {
	p.breakText()
	if !p.started || p.startedID != call.ID {
		bullet := p.st.green
		if r.IsError {
			bullet = p.st.red
		}
		p.toolLine(call, pv, bullet)
	}
	p.started, p.startedID = false, ""

	style := p.st.dim
	if r.IsError {
		style = p.st.red
	}
	out := strings.TrimRight(clean(r.Output), "\n")
	if strings.TrimSpace(out) == "" {
		p.act.line("  " + p.st.dim("(no output)"))
		return
	}
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if i == resultLines {
			p.act.line("  " + p.st.dim(fmt.Sprintf("… (+%d lines)", len(lines)-i)))
			break
		}
		p.act.line("  " + style(clip(l, resultWidth)))
	}
}

// toolLine prints "● <tool> <summary>".
func (p *printer) toolLine(call tools.Call, pv tools.Preview, bullet func(string) string) {
	s := bullet("●") + " " + p.st.bold(clean(call.Name))
	if sum := clip(oneLine(clean(pv.Summary)), summaryMax); sum != "" {
		s += " " + sum
	}
	p.act.line(s)
}

// OnInfo implements core.Observer.
func (p *printer) OnInfo(msg string) { p.note(msg) }

// status prints the dim line shown after a run: this run's tokens in and
// out, and how full the context is.
func (p *printer) status(before, after core.Stats) {
	if after.Requests == before.Requests {
		return // no model call was made
	}
	in := max(0, after.Usage.InputTokens-before.Usage.InputTokens)
	out := max(0, after.Usage.OutputTokens-before.Usage.OutputTokens)
	s := fmt.Sprintf("tokens %s in · %s out", human(in), human(out))
	switch {
	case after.ContextWindow > 0:
		s += fmt.Sprintf(" · context %d%% of %s",
			after.LastInputTokens*100/after.ContextWindow, human(after.ContextWindow))
	case after.LastInputTokens > 0:
		s += " · context " + human(after.LastInputTokens)
	}
	p.act.line(p.st.dim(s))
}
