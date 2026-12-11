package gemini

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// chunk is one SSE data payload: a GenerateContentResponse, or an error.
type chunk struct {
	Candidates []struct {
		Content struct {
			Parts []part `json:"parts"`
		} `json:"content"`
		FinishReason  string `json:"finishReason"`
		FinishMessage string `json:"finishMessage"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		PromptTokenCount        int `json:"promptTokenCount"`
		CandidatesTokenCount    int `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	Error *apiErrorBody `json:"error"`
}

// assembler turns streamed parts into blocks and events.
//
// Gemini streams whole parts: a text answer arrives as many small text
// parts, a function call as one complete part. Consecutive text parts (and
// consecutive thought parts) are joined into one block, which is what the
// non-streaming API would have returned. A thought signature is kept on the
// block made from the part that carried it; once a block holds a signature
// it is closed, so signed and unsigned parts are never merged after it.
type assembler struct {
	emit   func(llm.Event)
	newID  func() string
	blocks []llm.Block
	open   int // index of the text/thinking block still being extended, -1 = none

	finishReason  string
	finishMessage string
	blocked       string
	usage         llm.Usage
}

func newAssembler(emit func(llm.Event), newID func() string) *assembler {
	return &assembler{emit: emit, newID: newID, open: -1}
}

// handle processes one SSE data payload.
func (a *assembler) handle(p *Provider, data string) error {
	data = strings.TrimSpace(data)
	if data == "" {
		return nil
	}
	var c chunk
	if err := json.Unmarshal([]byte(data), &c); err != nil {
		return &llm.APIError{Provider: p.label(), Message: "invalid stream data: " + err.Error()}
	}
	if c.Error != nil {
		return &llm.APIError{
			Provider:  p.label(),
			Status:    c.Error.Code,
			Message:   llm.Redact(c.Error.text(), p.apiKey),
			Retryable: llm.IsRetryableStatus(c.Error.Code),
		}
	}
	if u := c.UsageMetadata; u != nil {
		// Counts are cumulative; the last chunk carries the final numbers.
		// promptTokenCount already includes the cached tokens.
		a.usage = llm.Usage{
			InputTokens:     u.PromptTokenCount,
			OutputTokens:    u.CandidatesTokenCount + u.ThoughtsTokenCount,
			CacheReadTokens: u.CachedContentTokenCount,
		}
	}
	if c.PromptFeedback != nil && c.PromptFeedback.BlockReason != "" {
		a.blocked = c.PromptFeedback.BlockReason
	}
	if len(c.Candidates) == 0 {
		return nil
	}
	cand := c.Candidates[0] // we never ask for more than one candidate
	for _, pt := range cand.Content.Parts {
		a.addPart(pt)
	}
	if cand.FinishReason != "" {
		a.finishReason = cand.FinishReason
		a.finishMessage = cand.FinishMessage
	}
	return nil
}

// addPart appends one streamed part.
func (a *assembler) addPart(pt part) {
	switch {
	case pt.FunctionCall != nil:
		a.open = -1
		fc := pt.FunctionCall
		id := fc.ID
		if id == "" {
			id = a.newID()
		} else {
			id = safeID(id)
		}
		b := llm.Block{Type: llm.BlockToolCall, ToolCallID: id, ToolName: fc.Name}
		b.ToolInput, b.Meta = toolInput(fc.Args)
		if pt.ThoughtSignature != "" {
			b.Meta = setMeta(b.Meta, metaSignature, pt.ThoughtSignature)
		}
		a.blocks = append(a.blocks, b)
		a.emit(llm.Event{Type: llm.EventToolCallStart, ToolName: fc.Name, ToolCallID: id})
	case pt.Thought:
		a.addText(llm.BlockThinking, pt.Text, pt.ThoughtSignature)
	default:
		// Text. Other part kinds (inline data, code execution, ...) are never
		// requested; they have no text, so at most their signature is kept.
		a.addText(llm.BlockText, pt.Text, pt.ThoughtSignature)
	}
}

// addText appends a text or thought part, joining it to the open block when
// that has the same type.
func (a *assembler) addText(typ llm.BlockType, text, sig string) {
	if text == "" && sig == "" {
		return
	}
	if text != "" {
		ev := llm.EventTextDelta
		if typ == llm.BlockThinking {
			ev = llm.EventThinkingDelta
		}
		a.emit(llm.Event{Type: ev, Text: text})
	}
	switch {
	case a.open >= 0 && a.blocks[a.open].Type == typ:
		a.blocks[a.open].Text += text
	case a.open >= 0 && text == "" && sig != "":
		// A bare signature (an empty part, as streaming sends at the end of
		// a reply) belongs to the block just before it, whatever its type.
	default:
		a.blocks = append(a.blocks, llm.Block{Type: typ, Text: text})
		a.open = len(a.blocks) - 1
	}
	if sig != "" {
		b := &a.blocks[a.open]
		b.Meta = setMeta(b.Meta, metaSignature, sig)
		a.open = -1
	}
}

// finish builds the response once the stream has ended.
func (a *assembler) finish(p *Provider) (*llm.Response, error) {
	if a.finishReason == "" {
		if a.blocked != "" {
			return nil, &llm.APIError{Provider: p.label(), Message: "prompt blocked by Gemini (" + a.blocked + ")"}
		}
		return nil, &llm.APIError{Provider: p.label(), Message: "stream ended unexpectedly", Retryable: true}
	}
	resp := &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, Blocks: a.blocks},
		Usage:   a.usage,
	}
	switch a.finishReason {
	case "STOP":
		resp.StopReason = llm.StopEndTurn
	case "MAX_TOKENS":
		resp.StopReason = llm.StopMaxTokens
	default:
		resp.StopReason = llm.StopOther
		msg := "Gemini stopped: " + a.finishReason
		if a.finishMessage != "" {
			msg += ": " + shorten(a.finishMessage, 300)
		}
		a.emit(llm.Event{Type: llm.EventInfo, Text: llm.Redact(msg, p.apiKey)})
	}
	if len(resp.Message.ToolCalls()) > 0 {
		resp.StopReason = llm.StopToolUse
	}
	return resp, nil
}

// toolInput normalises function call arguments to a JSON object. Anything
// else is replaced by {} and kept raw under Meta["raw_arguments"].
func toolInput(args json.RawMessage) (json.RawMessage, map[string]string) {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return json.RawMessage("{}"), nil
	}
	var buf bytes.Buffer // Compact also validates the JSON
	if trimmed[0] != '{' || json.Compact(&buf, trimmed) != nil {
		return json.RawMessage("{}"), map[string]string{"raw_arguments": string(args)}
	}
	return json.RawMessage(buf.Bytes()), nil
}

func setMeta(m map[string]string, k, v string) map[string]string {
	if m == nil {
		m = map[string]string{}
	}
	m[k] = v
	return m
}

// validID is the tool call id form required by llm.Block.
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// safeID maps an id into the llm.Block alphabet. Valid ids are kept; other
// ids get every disallowed byte replaced and are cut to 64 bytes. The
// mapping is deterministic, so a call and its result still pair up.
func safeID(id string) string {
	if validID.MatchString(id) {
		return id
	}
	b := []byte(id)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			b[i] = '_'
		}
	}
	if len(b) > 64 {
		b = b[:64]
	}
	if len(b) == 0 {
		return "call_0"
	}
	return string(b)
}

// shorten cuts s to at most n bytes on a rune boundary.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
