package claudecli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// The claude CLI runs with its built-in tools switched off, so thane's tools
// travel as text: the system prompt describes them, the model writes calls
// as <tool_call>{json}</tool_call>, and the whole conversation (including
// earlier calls and their results) is serialised into the prompt.

const (
	openCall  = "<tool_call>"
	closeCall = "</tool_call>"
	// resultTag starts a tool result. Only thane writes results; when the
	// model writes one itself right after a tool call it is inventing the
	// answer, so the reply is cut there (see filter.scanText).
	resultTag = "<tool_result"
)

// formatHelp must not tell the model that an escape "stands for" the real
// tag: a model that faithfully un-escapes quoted content (a file holding a
// <tool_call>, shown on request) would then write a working tool call into
// its reply. Inside the JSON of a tool call real tags are harmless (the
// decoder reads strings whole), and needed there so that edits of files
// holding these tags stay correct.
const formatHelp = `# Conversation format

You are given the conversation so far as <user> and <assistant> turns. Write only the next assistant turn, as plain text, without <user> or <assistant> tags.

Inside the turns, protocol tags that occur in content (file contents, command output, user text) are escaped with a backslash after the "<", for example <\/user> or <\/assistant>. Such an escape is part of the content: when you quote or show that content, reproduce it exactly as written and never turn it back into a real tag. Only inside the JSON of a tool call (for example the text you pass to an edit or write tool) write the original text, without the backslash.`

const toolHelp = `# Tools

Your built-in tools are disabled. You act only by calling the tools listed below; the program you run in executes each call (after the user approves it, when needed) and sends you the result.

To call a tool, write exactly:
<tool_call>{"name": "TOOL_NAME", "arguments": {...}}</tool_call>
The text between the tags is one JSON object: "name" is the tool's name and "arguments" is an object matching the tool's parameters. Do not put tool calls in code blocks or inline code (a call there is shown as text and not run) and do not use any other tool-call syntax.

You may write several tool calls in one reply; they run in order. After your last tool call, end your reply and wait. The results come back in the next user turn as <tool_result id="..." name="..." status="ok|error">...</tool_result>, one per call, in order. Never write a <tool_result> yourself and never guess what a tool returned. When no tool is needed, just answer.

## Available tools`

// buildSystemPrompt is thane's system prompt plus the conversation format and,
// when tools are offered, the tool protocol and the tool list.
func buildSystemPrompt(system string, specs []llm.ToolSpec) string {
	var b strings.Builder
	if s := strings.TrimSpace(system); s != "" {
		b.WriteString(s)
		b.WriteString("\n\n")
	}
	b.WriteString(formatHelp)
	if len(specs) == 0 {
		return b.String()
	}
	b.WriteString("\n\n")
	b.WriteString(toolHelp)
	for _, t := range specs {
		fmt.Fprintf(&b, "\n\n### %s\n", t.Name)
		if d := strings.TrimSpace(t.Description); d != "" {
			b.WriteString(d)
			b.WriteString("\n")
		}
		params := `{"type":"object","properties":{}}`
		var buf bytes.Buffer
		if len(t.Parameters) > 0 && json.Compact(&buf, t.Parameters) == nil {
			params = buf.String()
		}
		b.WriteString("Parameters (JSON Schema): ")
		b.WriteString(params)
	}
	return b.String()
}

// serializeHistory turns the conversation into the prompt text sent on
// stdin. Thinking blocks are dropped (claude cannot take them back) and Meta
// is ignored, so history from any provider works.
func serializeHistory(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		body := serializeBlocks(m.Blocks)
		if body == "" {
			continue
		}
		tag := "user"
		if m.Role == llm.RoleAssistant {
			tag = "assistant"
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "<%s>\n%s\n</%s>", tag, body, tag)
	}
	return b.String()
}

func serializeBlocks(blocks []llm.Block) string {
	var parts []string
	for _, bl := range blocks {
		switch bl.Type {
		case llm.BlockText:
			if strings.TrimSpace(bl.Text) != "" {
				parts = append(parts, escapeContent(bl.Text))
			}
		case llm.BlockToolCall:
			parts = append(parts, formatCall(bl))
		case llm.BlockToolResult:
			status := "ok"
			if bl.IsError {
				status = "error"
			}
			parts = append(parts, fmt.Sprintf("<tool_result id=\"%s\" name=\"%s\" status=\"%s\">\n%s\n</tool_result>",
				html.EscapeString(bl.ToolCallID), html.EscapeString(bl.ToolName), status, escapeContent(bl.ToolOutput)))
		}
	}
	return strings.Join(parts, "\n")
}

// formatCall writes a past tool call in the same form the model uses.
// json.Marshal escapes < and > inside strings, so the arguments can never
// contain a literal closing tag.
func formatCall(bl llm.Block) string {
	args := json.RawMessage(`{}`)
	if isJSONObject(bl.ToolInput) {
		args = bl.ToolInput
	}
	data, err := json.Marshal(struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{bl.ToolName, args})
	if err != nil { // unreachable: args was validated above
		data = []byte(`{}`)
	}
	return openCall + string(data) + closeCall
}

func isJSONObject(b []byte) bool {
	b = bytes.TrimSpace(b)
	return len(b) > 0 && b[0] == '{' && json.Valid(b)
}

// escapedTags are the structural tags of the prompt. A literal closing tag
// for one of them inside content (a file that mentions </tool_result>, say)
// would end that part of the prompt early, so it is written as <\/name>.
var escapedTags = []string{"assistant", "tool_call", "tool_result", "user"}

// escapedOpenTags are the tags the reply parser acts on. Their opening tags
// in content are written as <\name, so that quoted content (a file or a
// user message holding a tool call) never contains a well-formed call the
// model could copy into its reply.
var escapedOpenTags = []string{"tool_call", "tool_result"}

func escapeContent(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	var b strings.Builder
	for {
		i := strings.IndexByte(s, '<')
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i+1])
		s = s[i+1:]
		if strings.HasPrefix(s, "/") && startsWithTag(s[1:], escapedTags) || startsWithTag(s, escapedOpenTags) {
			b.WriteByte('\\')
		}
	}
}

// startsWithTag reports whether s begins with one of tags (any case)
// followed by something that cannot continue a tag name.
func startsWithTag(s string, tags []string) bool {
	for _, t := range tags {
		if len(s) < len(t) || !strings.EqualFold(s[:len(t)], t) {
			continue
		}
		if len(s) == len(t) {
			return true
		}
		c := s[len(t)]
		if !(c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

// parsedCall is one tool call found in the model text.
type parsedCall struct {
	Name    string
	Input   json.RawMessage // always a JSON object
	RawArgs string          // set when the arguments were not a usable object
}

// filter separates visible text from tool calls in model text that arrives
// in pieces. Tool-call markup is never passed to text, even when a tag is
// split across pieces: a tail that could be the start of a tag is held back
// until the next piece decides it. The same filter, fed the whole reply at
// once, builds the final blocks (parseReply), so what was streamed and what
// is stored always agree.
//
// A <tool_call> inside Markdown code (a fenced block or an inline code span)
// is text, never a call: the protocol forbids calls there, and a model that
// shows a file or output holding a call would otherwise run it. The code
// state at any position depends only on the text before it (see
// codeTracker), so it is the same however the reply is split.
type filter struct {
	text func(string)     // visible text (may be called with "")
	call func(parsedCall) // a complete, well-formed tool call

	buf     []byte // text mode: held-back tail; call mode: the call body so far
	inCall  bool
	checked int  // call mode: bytes of buf already searched for closeCall
	cut     bool // the model invented a tool result: everything after it is dropped
	calls   int  // complete tool calls so far
	code    codeTracker
}

func (f *filter) write(s string) {
	if f.cut {
		return
	}
	f.buf = append(f.buf, s...)
	f.scan(false)
}

// flush ends the input: held text is released and an unfinished tool call
// is shown as the plain text it is.
func (f *filter) flush() {
	if f.cut {
		return
	}
	f.scan(true)
}

func (f *filter) scan(final bool) {
	for !f.cut {
		if !f.inCall {
			if !f.scanText(final) {
				return
			}
			continue
		}
		c, n, st := scanCall(f.buf, &f.checked, final)
		switch st {
		case callIncomplete:
			return
		case callOK:
			f.call(c)
			f.calls++
			f.code.afterCall()
			f.buf = append(f.buf[:0], f.buf[n:]...)
			f.inCall = false
		case callBad:
			// Not a tool call after all: the opening tag is plain text and
			// the body is scanned again as text (it may hold a real call).
			// The first n bytes of the body were read as JSON before it
			// broke, so a tag in them sits inside a JSON string: content
			// the model was passing on (a quoted file holding a call, with
			// its quotes left unescaped), which is text, never a call.
			skip := openCall + string(f.buf[:n])
			f.text(skip)
			f.code.feed([]byte(skip))
			f.buf = append(f.buf[:0], f.buf[n:]...)
			f.inCall = false
		}
	}
}

// scanText passes the text in buf on until the next live marker: a tool
// call outside code, or an invented tool result. It reports whether a tool
// call has started (the filter is then in call mode).
func (f *filter) scanText(final bool) bool {
	b := f.buf
	pos := 0 // b[:pos] is text already fed to f.code
	for {
		j := bytes.IndexByte(b[pos:], '<')
		if j < 0 {
			f.code.feed(b[pos:])
			f.text(string(b))
			f.buf = f.buf[:0]
			return false
		}
		j += pos
		f.code.feed(b[pos:j])
		pos = j
		kind, n := matchMarker(b[j:])
		switch {
		case kind == markPartial && !final:
			// Hold back what may still become a marker.
			f.text(string(b[:j]))
			f.buf = append(f.buf[:0], b[j:]...)
			return false
		case kind == markCall && !f.code.inCode():
			f.text(string(b[:j]))
			f.buf = append(f.buf[:0], b[j+n:]...)
			f.inCall, f.checked = true, 0
			return true
		case kind == markResult && f.calls > 0 && f.code.atLineStart() && !f.code.inCode():
			// A result tag where a result would go: after a tool call, at
			// the start of a line, outside code. A mention of the tag in
			// prose or code (common when working on code like thane's own)
			// is just text, and later calls in the reply still count.
			f.text(string(b[:j]))
			f.cut, f.buf = true, nil
			return false
		}
		// Not a live marker: the '<' is plain text.
		f.code.feed(b[j : j+1])
		pos = j + 1
	}
}

type markKind int

const (
	markNone    markKind = iota
	markPartial          // b is a proper prefix of a marker: more text decides
	markCall             // openCall
	markResult           // "<tool_result>" or `<tool_result id="`
)

// maxResultBlanks is the most blanks matchMarker accepts between
// "<tool_result" and `id="`.
const maxResultBlanks = 16

// matchMarker looks at b, which starts with '<', and returns which marker
// starts there and its length.
func matchMarker(b []byte) (markKind, int) {
	if bytes.HasPrefix(b, []byte(openCall)) {
		return markCall, len(openCall)
	}
	if len(b) < len(openCall) && strings.HasPrefix(openCall, string(b)) {
		return markPartial, 0
	}
	if !bytes.HasPrefix(b, []byte(resultTag)) {
		if len(b) < len(resultTag) && strings.HasPrefix(resultTag, string(b)) {
			return markPartial, 0
		}
		return markNone, 0
	}
	// Only a structural opening counts: the tag closed at once, or followed
	// by blanks and the id attribute thane writes first. "<tool_result" in a
	// string literal, or "<tool_results", is not one.
	rest := b[len(resultTag):]
	if len(rest) == 0 {
		return markPartial, 0
	}
	if rest[0] == '>' {
		return markResult, len(resultTag) + 1
	}
	ws := 0
	for ws < len(rest) && ws <= maxResultBlanks && (rest[ws] == ' ' || rest[ws] == '\t') {
		ws++
	}
	// thane writes one blank there. A longer run is not a result tag; the cap
	// also bounds the tail held back while blanks keep arriving (each new
	// piece scans it again, so an unbounded hold would be quadratic).
	if ws == 0 || ws > maxResultBlanks {
		return markNone, 0
	}
	const id = `id="`
	attr := rest[ws:]
	switch {
	case bytes.HasPrefix(attr, []byte(id)):
		return markResult, len(resultTag) + ws + len(id)
	case len(attr) < len(id) && strings.HasPrefix(id, string(attr)):
		return markPartial, 0
	}
	return markNone, 0
}

// codeTracker follows just enough Markdown in the visible text to tell
// whether a position is inside code: a fenced block (``` or ~~~) or an
// inline code span (`...`). It is fed the text byte by byte, in order, so
// its answer at a position depends only on the text before it.
//
// It approximates CommonMark, and where it differs it errs towards "code",
// which can only turn a call into text, never text into a call:
//   - a line whose first characters, after blanks, '>' and list-marker
//     characters, are 3 or more ` or ~ opens a fenced block, whatever
//     follows on the line;
//   - the block ends at a line holding only a run of the same character,
//     at least as long, after blanks and exactly as many '>' as the opening
//     line had (no deeper than 3 columns past the opening run). A "> ```"
//     line inside a block opened outside a quote is content, as in
//     CommonMark: quoted content (a Markdown file with a quoted fence) must
//     not end the block it is shown in;
//   - an inline code span opened by a backtick run that is never closed
//     lasts to the end of its paragraph (a blank line, or a line holding
//     only '>' and blanks), where CommonMark would treat the backticks as
//     literal;
//   - when a line that may start a new block (a list item, another quote
//     depth, a heading, a thematic break or setext underline) comes while
//     a span is open, the next run of the span's length is read as opening
//     a span rather than closing one: in CommonMark the old span never
//     existed (spans do not cross blocks) and that run opens a new one.
//     Reading it as a close would let quoted text with one stray backtick
//     flip what counts as code on the following list items.
type codeTracker struct {
	fence      byte // '`' or '~' inside a fenced block, else 0
	fenceLen   int  // length of the run that opened the block
	fenceCol   int  // column at which that run started
	fenceQuote int  // number of '>' before that run
	span       int  // inside an inline code span: length of its opening backtick run
	spanQuote  int  // number of '>' on the line where that span opened
	spanBlock  bool // since the span opened, a line began that may start a new block

	// The current line. The zero value is the start of a line.
	pastPrefix bool // something other than blanks, '>' or list-marker characters was seen
	listy      bool // the prefix holds a list-marker character
	quote      int  // number of '>' in the prefix
	col        int  // width of the prefix in columns
	nonBlank   bool // the line holds something other than blanks
	closing    bool // in a fenced block: this line may still be its closing fence
	run        int  // length of the current run of runChar
	runChar    byte // '`' or '~'
	runLead    bool // the current run started right after the prefix
}

func (t *codeTracker) feed(b []byte) {
	for _, c := range b {
		t.add(c)
	}
}

func (t *codeTracker) add(c byte) {
	if t.run > 0 && c != t.runChar {
		t.endRun()
	}
	switch c {
	case '\n':
		t.endLine()
		return
	case '`', '~':
		if t.run == 0 {
			t.runChar, t.runLead = c, !t.pastPrefix
			if !t.pastPrefix {
				t.endPrefix(c)
			}
			t.closing = false // more than one run: not a closing fence
		}
		t.run++
		t.nonBlank = true
		return
	case ' ', '\t', '\r':
		if !t.pastPrefix {
			switch c {
			case ' ':
				t.col++
			case '\t':
				t.col += 4 - t.col%4
			}
		}
		return
	}
	t.nonBlank = true
	t.closing = false // text after the fence run: not a closing fence
	if t.pastPrefix {
		return
	}
	switch {
	case c == '>':
		t.col++
		t.quote++
	case c == '-' || c == '*' || c == '+' || c == '.' || c == ')' || c >= '0' && c <= '9':
		t.col++
		t.listy = true
	default:
		t.endPrefix(c)
	}
}

// endPrefix is called at the first character of a line after its prefix
// (blanks, '>' and list-marker characters). c is that character, or 0 when
// the line holds nothing else.
func (t *codeTracker) endPrefix(c byte) {
	t.pastPrefix = true
	if t.span > 0 && (t.listy || t.quote != t.spanQuote || c == '#' || c == '=' || c == '_') {
		t.spanBlock = true
	}
}

// endRun handles a complete run of backticks or tildes.
func (t *codeTracker) endRun() {
	n, c, lead := t.run, t.runChar, t.runLead
	t.run = 0
	switch {
	case t.fence != 0:
		// In a fenced block only its closing fence matters; the rest of
		// the line must be blank (see add and endLine).
		t.closing = lead && !t.listy && t.quote == t.fenceQuote && c == t.fence && n >= t.fenceLen && t.col <= t.fenceCol+3
	case lead && n >= 3:
		// Blocks come before inline code in Markdown: a fence line ends
		// any open code span.
		t.fence, t.fenceLen, t.fenceCol, t.fenceQuote, t.span = c, n, t.col, t.quote, 0
	case c == '`' && t.span == 0:
		t.span, t.spanQuote, t.spanBlock = n, t.quote, false
	case c == '`' && t.span == n && t.spanBlock:
		// A new block may have begun since the span opened: this run may
		// open a span there rather than close the old one, so stay in code
		// (see codeTracker).
		t.spanQuote, t.spanBlock = t.quote, false
	case c == '`' && t.span == n:
		t.span = 0
	}
}

func (t *codeTracker) endLine() {
	switch {
	case t.fence != 0 && t.closing:
		t.fence = 0
	case t.fence == 0 && !t.pastPrefix && !t.listy:
		// A blank line (also one holding only '>', blank inside a quote)
		// ends the paragraph and any span left open in it.
		t.span = 0
	case t.fence == 0 && !t.pastPrefix:
		t.endPrefix(0) // a line like "---" or "- " may start a new block
	}
	t.startLine()
}

func (t *codeTracker) startLine() {
	t.pastPrefix, t.listy, t.quote, t.col, t.nonBlank, t.closing = false, false, 0, 0, false, false
}

// afterCall notes a tool call: calls only happen outside code, and what
// follows one is treated like the start of a new line.
func (t *codeTracker) afterCall() {
	if t.run > 0 {
		t.endRun() // the call's '<' ended the run (as inCode assumed)
	}
	t.startLine()
}

// inCode reports whether text at the current position is inside code. A
// pending run is judged as if it ended here (the caller is looking at a
// '<', which ends it).
func (t *codeTracker) inCode() bool {
	s := *t
	if s.run > 0 {
		s.endRun()
	}
	return s.fence != 0 || s.span > 0
}

// atLineStart reports whether only blanks precede the current position on
// its line (or since the last tool call).
func (t *codeTracker) atLineStart() bool { return !t.nonBlank }

type callState int

const (
	callIncomplete callState = iota
	callOK
	callBad
)

// scanCall looks at the text after an opening <tool_call> tag. A call is
// complete when a JSON object, decoded with json.Decoder (so a closing tag
// inside a JSON string does not end it), is followed by optional whitespace
// and </tool_call>. n is the number of bytes of body the call used; for
// callBad, the number of bytes read as JSON before the decoder failed.
// checked lets a growing body be decoded only when a new closing tag has
// arrived, instead of on every piece.
func scanCall(body []byte, checked *int, final bool) (c parsedCall, n int, st callState) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 {
		if final {
			return c, 0, callBad
		}
		return c, 0, callIncomplete
	}
	if trimmed[0] != '{' {
		return c, 0, callBad
	}
	if !final {
		from := *checked - (len(closeCall) - 1)
		if from < 0 {
			from = 0
		}
		*checked = len(body)
		if !bytes.Contains(body[from:], []byte(closeCall)) {
			return c, 0, callIncomplete
		}
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		if !final && (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) {
			return c, 0, callIncomplete
		}
		return c, len(body) - len(trimmed) + jsonPrefix(trimmed, err), callBad
	}
	after := trimmed[dec.InputOffset():]
	rest := bytes.TrimLeft(after, " \t\r\n")
	if !bytes.HasPrefix(rest, []byte(closeCall)) {
		if !final && strings.HasPrefix(closeCall, string(rest)) {
			return c, 0, callIncomplete // the closing tag is still arriving
		}
		return c, 0, callBad
	}
	c, ok := decodeCall(raw)
	if !ok {
		return c, 0, callBad
	}
	n = len(body) - len(rest) + len(closeCall)
	return c, n, callOK
}

// jsonPrefix is how many bytes of b the decoder read as valid JSON before
// failing with err. A '<' in them can only be inside a JSON string. The
// character that broke the JSON is not counted (it may start a real tag).
// The result depends only on b up to the error, so it is the same however
// the reply was split.
func jsonPrefix(b []byte, err error) int {
	var se *json.SyntaxError
	if !errors.As(err, &se) || se.Offset < 1 || se.Offset > int64(len(b)) {
		return 0
	}
	k := int(se.Offset) - 1
	for k > 0 && !utf8.RuneStart(b[k]) {
		k--
	}
	return k
}

// decodeCall reads {"name": ..., "arguments": {...}}. "parameters" is
// accepted for "arguments" (some models use it). A call needs a name.
func decodeCall(raw json.RawMessage) (parsedCall, bool) {
	var v struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return parsedCall{}, false
	}
	name := strings.TrimSpace(v.Name)
	if name == "" {
		return parsedCall{}, false
	}
	args := v.Arguments
	if len(args) == 0 {
		args = v.Parameters
	}
	input, rawArgs := normalizeArgs(args)
	return parsedCall{Name: name, Input: input, RawArgs: rawArgs}, true
}

// normalizeArgs returns the arguments as a compact JSON object. Arguments
// sent as a JSON string holding an object are unwrapped. Anything else gives
// {} plus the raw text, which the agent reports back to the model.
func normalizeArgs(args json.RawMessage) (json.RawMessage, string) {
	s := bytes.TrimSpace(args)
	if len(s) == 0 || string(s) == "null" {
		return json.RawMessage(`{}`), ""
	}
	if s[0] == '"' {
		var inner string
		if json.Unmarshal(s, &inner) == nil {
			s = bytes.TrimSpace([]byte(inner))
		}
	}
	var buf bytes.Buffer
	if len(s) > 0 && s[0] == '{' && json.Compact(&buf, s) == nil {
		return buf.Bytes(), ""
	}
	return json.RawMessage(`{}`), string(s)
}

// parseReply splits a complete reply into text and tool_call blocks. ids
// names the calls in order. cut reports that the model began writing a tool
// result itself and the rest of the reply was dropped.
func parseReply(text string, ids func(n int) string) (blocks []llm.Block, cut bool) {
	var pending strings.Builder
	flushText := func() {
		if strings.TrimSpace(pending.String()) != "" {
			blocks = append(blocks, llm.Block{Type: llm.BlockText, Text: pending.String()})
		}
		pending.Reset()
	}
	n := 0
	f := &filter{
		text: func(s string) { pending.WriteString(s) },
		call: func(c parsedCall) {
			flushText()
			n++
			blocks = append(blocks, callBlock(c, ids(n)))
		},
	}
	f.write(text)
	f.flush()
	flushText()
	return blocks, f.cut
}

func callBlock(c parsedCall, id string) llm.Block {
	b := llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: c.Name, ToolInput: c.Input}
	if c.RawArgs != "" {
		b.Meta = map[string]string{"raw_arguments": c.RawArgs}
	}
	return b
}
