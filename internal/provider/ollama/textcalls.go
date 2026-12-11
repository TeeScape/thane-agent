package ollama

import (
	"encoding/json"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Small local models sometimes write a tool call as text instead of using
// the tool_calls field, either as the whole reply
//
//	{"name": "read_file", "arguments": {"path": "go.mod"}}
//
// or wrapped in the tags of their chat template
//
//	<tool_call>{"name": "read_file", "arguments": {"path": "go.mod"}}</tool_call>
//
// When the reply has no native tool calls, such text is turned into real
// tool calls, but only for tools offered in the request. The calls still go
// through the agent's permission gate like any other call.
//
// A real call ends the model's turn, so a tagged call counts only when
// nothing but whitespace (or more calls) follows it. A reply that goes on
// after a call ("That is just an example; I will not run it.") is showing
// or quoting it, e.g. from a README or tool output, and that call stays
// text. This holds for every call, not only the last one: in "the README
// says <call A>; I will not run that. Instead: <call B>" only B is run.
// A call on a Markdown quote line ("> <tool_call>...") is quoted too. The
// one exception is the closing fence of a call the model wrapped in a
// ```-fenced block, which small models sometimes do.

const (
	openTag  = "<tool_call>"
	closeTag = "</tool_call>"
)

// parseTextToolCalls returns text split into text and tool_call blocks (ids
// not yet set), or nil when it holds no call to a known tool or the calls
// are only quoted (see above). before is the part of the reply that comes
// before text and was already shown; it is not parsed, only used to see
// whether the calls start a fenced code block or a quote line.
func parseTextToolCalls(before, text string, known map[string]bool) []llm.Block {
	if len(known) == 0 {
		return nil
	}
	// The whole reply is one JSON object.
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") {
		if b, ok := callFromJSON(json.RawMessage(t), known); ok {
			return []llm.Block{b}
		}
	}
	// <tool_call>{...}</tool_call> sections. Only the last run of calls
	// with nothing but whitespace between them can be real: a call that is
	// followed by other text is an example and stays part of the text before
	// the run. Text after the run makes the run an example too (endsReply).
	type tagged struct {
		start, end int // byte offsets in text: opening tag .. end of call
		b          llm.Block
	}
	var run []tagged
	for pos := 0; ; {
		i := strings.Index(text[pos:], openTag)
		if i < 0 {
			break
		}
		start := pos + i
		after := start + len(openTag)
		b, n, ok := taggedCall(text[after:], known)
		if !ok {
			// Not a usable call: keep the tag as text and look further.
			pos = after
			continue
		}
		if k := len(run); k > 0 && strings.TrimSpace(text[run[k-1].end:start]) != "" {
			run = run[:0] // text after those calls: they were only shown
		}
		run = append(run, tagged{start: start, end: after + n, b: b})
		pos = after + n
	}
	if len(run) == 0 {
		return nil
	}
	lead := text[:run[0].start]            // text before the run, earlier calls included
	trailing := text[run[len(run)-1].end:] // text after the run
	if quoteLine(before+lead) || !endsReply(before+lead, trailing) {
		return nil
	}
	var out []llm.Block
	if s := strings.TrimSpace(lead); s != "" {
		out = append(out, llm.Block{Type: llm.BlockText, Text: s})
	}
	for _, c := range run {
		out = append(out, c.b)
	}
	if s := strings.TrimSpace(trailing); s != "" {
		out = append(out, llm.Block{Type: llm.BlockText, Text: s})
	}
	return out
}

// quoteLine reports whether lead, the reply up to a call, ends in a line
// that starts a Markdown block quote ("> "), i.e. the call is quoted.
func quoteLine(lead string) bool {
	line := lead[strings.LastIndex(lead, "\n")+1:]
	return strings.HasPrefix(strings.TrimSpace(line), ">")
}

// endsReply reports whether trailing, the text after the last tagged call,
// lets the calls stand: it must be blank, or the closing ``` of a fence
// that is opened on the last line of lead, right before the run of calls.
func endsReply(lead, trailing string) bool {
	t := strings.TrimSpace(trailing)
	if t == "" {
		return true
	}
	if t != "```" {
		return false
	}
	fences := 0 // fence lines in lead; odd = a fence is open
	last := ""  // the last non-blank line of lead
	for _, line := range strings.Split(lead, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		last = line
		if strings.HasPrefix(line, "```") {
			fences++
		}
	}
	return fences%2 == 1 && strings.HasPrefix(last, "```")
}

// taggedCall decodes the JSON object that follows an opening tag and
// expects the closing tag after it (or the end of the text, when the model
// stopped before writing it). It returns the call and the number of bytes
// of s it used. A json.Decoder reads exactly one value, so a "</tool_call>"
// inside a JSON string does not end the call early.
func taggedCall(s string, known map[string]bool) (llm.Block, int, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return llm.Block{}, 0, false
	}
	b, ok := callFromJSON(raw, known)
	if !ok {
		return llm.Block{}, 0, false
	}
	end := int(dec.InputOffset())
	tail := s[end:]
	trimmed := strings.TrimLeft(tail, " \t\r\n")
	switch {
	case strings.HasPrefix(trimmed, closeTag):
		return b, end + len(tail) - len(trimmed) + len(closeTag), true
	case trimmed == "":
		return b, len(s), true
	}
	return llm.Block{}, 0, false
}

// callFromJSON accepts {"name": <known tool>, "arguments"|"parameters":
// {...}}; the arguments may also be a JSON string holding an object.
func callFromJSON(raw json.RawMessage, known map[string]bool) (llm.Block, bool) {
	var c struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	}
	if !isObject(raw) || json.Unmarshal(raw, &c) != nil || !known[c.Name] {
		return llm.Block{}, false
	}
	args := c.Arguments
	if len(args) == 0 {
		args = c.Parameters
	}
	if len(args) == 0 {
		return llm.Block{}, false
	}
	input, bad := normalizeArgs(args)
	if bad != "" {
		return llm.Block{}, false
	}
	return llm.Block{Type: llm.BlockToolCall, ToolName: c.Name, ToolInput: input}, true
}

// textGate decides which streamed text is shown at once. When tools are
// offered, text that may turn out to be a tool call written as text is
// held back until the stream ends, so raw call JSON does not flash on the
// user's screen:
//   - while nothing has been shown and the reply so far is blank or starts
//     with "{" (a possible whole-reply JSON call);
//   - from the first "<tool_call>" on (and a trailing piece that may be the
//     start of that tag, split across chunks).
type textGate struct {
	active bool            // hold-back enabled
	text   strings.Builder // all text so far
	n      int             // bytes of text already released
	hold   bool            // an opening tag was seen: hold the rest
}

// add records s and returns the text that may be shown now.
func (g *textGate) add(s string) string {
	g.text.WriteString(s)
	all := g.text.String()
	if !g.active {
		return g.release(len(all))
	}
	if g.hold {
		return ""
	}
	if g.n == 0 {
		if t := strings.TrimLeft(all, " \t\r\n"); t == "" || t[0] == '{' {
			return ""
		}
	}
	pending := all[g.n:]
	if i := strings.Index(pending, openTag); i >= 0 {
		g.hold = true
		return g.release(g.n + i)
	}
	return g.release(len(all) - partialTag(pending))
}

// release passes on the text up to byte offset upTo.
func (g *textGate) release(upTo int) string {
	s := g.text.String()[g.n:upTo]
	g.n = upTo
	return s
}

// flush releases everything held.
func (g *textGate) flush() string { return g.release(g.text.Len()) }

// held is the text not released yet; shown is the text released.
func (g *textGate) held() string  { return g.text.String()[g.n:] }
func (g *textGate) shown() string { return g.text.String()[:g.n] }

// partialTag returns the length of the longest suffix of s that is a
// proper prefix of openTag.
func partialTag(s string) int {
	for n := min(len(s), len(openTag)-1); n > 0; n-- {
		if s[len(s)-n:] == openTag[:n] {
			return n
		}
	}
	return 0
}
