package ollama

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// stream assembles one response from the chunks of /api/chat and emits
// the streaming events.
type stream struct {
	emit   func(llm.Event)
	known  map[string]bool // tool names offered in the request
	gate   textGate        // decides when streamed text is shown
	parts  []*part         // blocks in the order the model produced them
	native bool            // the model used the tool_calls field
	ids    map[string]bool // tool call ids used in this response
	usage  llm.Usage
	reason string // done_reason
	done   bool   // the final chunk ("done": true) arrived
}

// part is a block being assembled; text and thinking grow chunk by chunk.
type part struct {
	typ  llm.BlockType
	text strings.Builder
	call llm.Block // tool_call blocks
}

func newStream(specs []llm.ToolSpec, emit func(llm.Event)) *stream {
	known := map[string]bool{}
	for _, t := range specs {
		known[t.Name] = true
	}
	return &stream{
		emit:  emit,
		known: known,
		gate:  textGate{active: len(known) > 0},
		ids:   map[string]bool{},
	}
}

// add processes one chunk.
func (s *stream) add(c *chatChunk) {
	if t := c.Message.Thinking; t != "" {
		s.appendText(llm.BlockThinking, t)
		s.emit(llm.Event{Type: llm.EventThinkingDelta, Text: t})
	}
	if t := c.Message.Content; t != "" {
		s.appendText(llm.BlockText, t)
		if show := s.gate.add(t); show != "" {
			s.emit(llm.Event{Type: llm.EventTextDelta, Text: show})
		}
	}
	for _, tc := range c.Message.ToolCalls {
		if !s.native {
			// The model calls tools natively: no text fallback needed, so
			// show any text held back so far.
			s.native = true
			s.gate.active = false
			if rest := s.gate.flush(); rest != "" {
				s.emit(llm.Event{Type: llm.EventTextDelta, Text: rest})
			}
		}
		// Ollama sends each call complete (name and arguments together).
		input, raw := normalizeArgs(tc.Function.Arguments)
		b := llm.Block{Type: llm.BlockToolCall, ToolCallID: s.newID(tc.ID),
			ToolName: tc.Function.Name, ToolInput: input}
		if raw != "" {
			b.Meta = map[string]string{"raw_arguments": raw}
		}
		s.parts = append(s.parts, &part{typ: llm.BlockToolCall, call: b})
		s.emit(llm.Event{Type: llm.EventToolCallStart, ToolName: b.ToolName, ToolCallID: b.ToolCallID})
	}
	if c.Done {
		s.done = true
		s.reason = c.DoneReason
		s.usage = llm.Usage{
			// prompt_eval_count is the whole prompt; the cached count is
			// the part of it served from Ollama's prompt cache.
			InputTokens:     c.PromptEvalCount,
			OutputTokens:    c.EvalCount,
			CacheReadTokens: c.PromptEvalCachedCount,
		}
	}
}

func (s *stream) appendText(typ llm.BlockType, t string) {
	if n := len(s.parts); n > 0 && s.parts[n-1].typ == typ {
		s.parts[n-1].text.WriteString(t)
		return
	}
	p := &part{typ: typ}
	p.text.WriteString(t)
	s.parts = append(s.parts, p)
}

// newID returns the id the API gave when it is valid and not used yet in
// this response, else a random one.
func (s *stream) newID(given string) string {
	id := given
	for !validID(id) || s.ids[id] {
		id = randomID()
	}
	s.ids[id] = true
	return id
}

// randomID returns "call_" and 24 random hex digits. Ids must be unique
// across the whole history, which may be resumed or continued with another
// provider (Anthropic rejects repeated tool_use ids); a counter would start
// again at call_1 in every response.
func randomID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Not expected on supported systems; time plus a counter still
		// differs between calls and between runs.
		return fmt.Sprintf("call_%x_%d", time.Now().UnixNano(), idSeq.Add(1))
	}
	return "call_" + hex.EncodeToString(b[:])
}

var idSeq atomic.Uint64

// validID reports whether id matches ^[A-Za-z0-9_-]{1,64}$.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		ok := r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// finish builds the response once the final chunk has arrived.
func (s *stream) finish() *llm.Response {
	var blocks []llm.Block
	converted := false
	if s.gate.active && !s.native {
		if conv := parseTextToolCalls(s.gate.shown(), s.gate.held(), s.known); conv != nil {
			// A tool call written as text: replace the text blocks by the
			// text already shown (if any) and the parsed blocks.
			converted = true
			for _, p := range s.parts {
				if p.typ == llm.BlockThinking {
					blocks = append(blocks, p.block())
				}
			}
			if lead := strings.TrimSpace(s.gate.shown()); lead != "" {
				blocks = append(blocks, llm.Block{Type: llm.BlockText, Text: lead})
			}
			for _, b := range conv {
				if b.Type == llm.BlockToolCall {
					b.ToolCallID = s.newID("")
					s.emit(llm.Event{Type: llm.EventToolCallStart, ToolName: b.ToolName, ToolCallID: b.ToolCallID})
				} else {
					s.emit(llm.Event{Type: llm.EventTextDelta, Text: b.Text})
				}
				blocks = append(blocks, b)
			}
		}
	}
	if !converted {
		if rest := s.gate.flush(); rest != "" {
			s.emit(llm.Event{Type: llm.EventTextDelta, Text: rest})
		}
		for _, p := range s.parts {
			blocks = append(blocks, p.block())
		}
	}

	hasCalls := false
	for _, b := range blocks {
		if b.Type == llm.BlockToolCall {
			hasCalls = true
		}
	}
	stop := llm.StopEndTurn
	switch {
	case hasCalls:
		stop = llm.StopToolUse
	case s.reason == "" || s.reason == "stop":
	case s.reason == "length":
		stop = llm.StopMaxTokens
	default: // e.g. "load", "unload"
		stop = llm.StopOther
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Blocks: blocks},
		StopReason: stop,
		Usage:      s.usage,
	}
}

func (p *part) block() llm.Block {
	switch p.typ {
	case llm.BlockToolCall:
		return p.call
	case llm.BlockThinking:
		return llm.Block{Type: llm.BlockThinking, Text: p.text.String(),
			Meta: map[string]string{metaThinking: "1"}}
	}
	return llm.Block{Type: p.typ, Text: p.text.String()}
}

// normalizeArgs turns the arguments of a native tool call into a JSON
// object. Ollama sends an object; a JSON string holding an object is
// accepted too. Anything else gives {} plus the raw text (for
// Meta["raw_arguments"]).
func normalizeArgs(raw json.RawMessage) (json.RawMessage, string) {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return json.RawMessage(`{}`), ""
	}
	if isObject(json.RawMessage(t)) {
		return compact(t), ""
	}
	var s string
	if json.Unmarshal([]byte(t), &s) == nil {
		if strings.TrimSpace(s) == "" {
			return json.RawMessage(`{}`), ""
		}
		if isObject(json.RawMessage(s)) {
			return compact(s), ""
		}
		return json.RawMessage(`{}`), s
	}
	return json.RawMessage(`{}`), t
}

// compact removes insignificant whitespace from a valid JSON text.
func compact(s string) json.RawMessage {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(s)); err != nil {
		return json.RawMessage(s) // cannot happen: s was validated
	}
	return buf.Bytes()
}
