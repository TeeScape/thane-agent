package anthropic

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// maxResponseBytes bounds the text, thinking and tool input one response
// may accumulate (far above any real max_tokens), so a broken or hostile
// endpoint cannot exhaust memory. Content given whole in
// content_block_start counts as well as deltas.
const maxResponseBytes = 64 << 20

// partOverhead is charged against maxResponseBytes for every new block, so
// an endless series of empty blocks with fresh indexes is bounded too.
const partOverhead = 256

// errDone stops llm.ReadSSE after message_stop.
var errDone = errors.New("done")

// ---- wire types for stream events ----

type apiUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

type apiError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// streamEvent is the union of every event payload; Type selects which
// fields are meaningful.
type streamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage apiUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		Data      string          `json:"data"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		StopReason  string `json:"stop_reason"`
		StopDetails *struct {
			Category string `json:"category"`
		} `json:"stop_details"`
	} `json:"delta"`
	Usage *apiUsage `json:"usage"`
	Error *apiError `json:"error"`
}

// part is one content block being assembled.
type part struct {
	kind  string          // text, thinking, redacted, tool_use; "" = ignored type
	buf   strings.Builder // text, thinking text, or tool input JSON
	sig   strings.Builder // thinking signature
	data  string          // redacted_thinking payload
	id    string          // tool_use
	name  string          // tool_use
	input json.RawMessage // tool_use input given in content_block_start
}

// stream assembles one response from SSE events. Events are handled on the
// goroutine that called Stream, which is also where onEvent runs.
type stream struct {
	provider string
	secret   string
	emit     func(llm.Event)

	parts     []*part
	byIndex   map[int]*part
	toolCalls int
	size      int // bytes accumulated, see maxResponseBytes
	limit     int // maxResponseBytes; tests lower it
	stop      string
	category  string // stop_details.category of a refusal
	usage     apiUsage
	done      bool
}

func newStream(provider, secret string, emit func(llm.Event)) *stream {
	return &stream{provider: provider, secret: secret, emit: emit, byIndex: map[int]*part{}, limit: maxResponseBytes}
}

// grow adds n bytes to the response size and fails once it passes the
// limit, with a non-retryable *llm.APIError (as the openai adapter does).
func (s *stream) grow(n int) error {
	s.size += n
	if s.size > s.limit {
		return &llm.APIError{Provider: s.provider,
			Message: fmt.Sprintf("the response exceeds %d bytes; stopped reading it", s.limit)}
	}
	return nil
}

// handle processes one SSE event. It returns errDone after message_stop and
// an *llm.APIError for an error event.
func (s *stream) handle(ev llm.SSEEvent) error {
	if strings.TrimSpace(ev.Data) == "" {
		return nil
	}
	var e streamEvent
	if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
		return fmt.Errorf("%s: malformed stream event: %v", s.provider, err)
	}
	typ := e.Type
	if typ == "" {
		typ = ev.Event
	}
	switch typ {
	case "message_start":
		if e.Message != nil {
			s.addUsage(e.Message.Usage)
		}
	case "content_block_start":
		return s.start(e)
	case "content_block_delta":
		return s.delta(e)
	case "message_delta":
		if e.Delta != nil && e.Delta.StopReason != "" {
			s.stop = e.Delta.StopReason
			if s.stop == "refusal" {
				msg := "the model declined to continue (refusal)"
				if d := e.Delta.StopDetails; d != nil && d.Category != "" {
					s.category = d.Category
					msg = fmt.Sprintf("the model declined to continue (refusal: %s)", d.Category)
				}
				s.emit(llm.Event{Type: llm.EventInfo, Text: msg})
			}
		}
		if e.Usage != nil {
			s.addUsage(*e.Usage)
		}
	case "message_stop":
		s.done = true
		return errDone
	case "error":
		return s.apiError(e.Error)
	}
	// ping, content_block_stop and event types added later need no action:
	// blocks are finalised in response().
	return nil
}

func (s *stream) start(e streamEvent) error {
	cb := e.ContentBlock
	if cb == nil || s.byIndex[e.Index] != nil {
		return nil // malformed or duplicate start: ignore rather than guess
	}
	// Counted before anything is kept: a server could otherwise open any
	// number of blocks, each carrying up to an SSE line of text.
	if err := s.grow(partOverhead + len(cb.Text) + len(cb.Thinking) + len(cb.Signature) +
		len(cb.Input) + len(cb.Data) + len(cb.ID) + len(cb.Name)); err != nil {
		return err
	}
	p := &part{}
	switch cb.Type {
	case "text":
		p.kind = "text"
		s.appendText(p, cb.Text)
	case "thinking":
		p.kind = "thinking"
		s.appendThinking(p, cb.Thinking)
		p.sig.WriteString(cb.Signature)
	case "redacted_thinking":
		p.kind = "redacted"
		p.data = cb.Data
	case "tool_use":
		p.kind = "tool_use"
		s.toolCalls++
		p.id = cb.ID
		if p.id == "" {
			// Random, not "call_<n>": a per-stream counter would repeat the
			// same id in every response, and the API rejects a history whose
			// tool_use ids are not unique.
			p.id = newCallID()
		}
		p.id = sanitizeID(p.id)
		p.name = cb.Name
		p.input = cb.Input
		s.emit(llm.Event{Type: llm.EventToolCallStart, ToolName: p.name, ToolCallID: p.id})
	default:
		// server_tool_use, fallback and other types thane does not use: the
		// block is tracked so its deltas are recognised and skipped.
	}
	s.parts = append(s.parts, p)
	s.byIndex[e.Index] = p
	return nil
}

func (s *stream) delta(e streamEvent) error {
	p, d := s.byIndex[e.Index], e.Delta
	if p == nil || d == nil {
		return nil
	}
	if err := s.grow(len(d.Text) + len(d.Thinking) + len(d.PartialJSON) + len(d.Signature)); err != nil {
		return err
	}
	switch {
	case d.Type == "text_delta" && p.kind == "text":
		s.appendText(p, d.Text)
	case d.Type == "thinking_delta" && p.kind == "thinking":
		s.appendThinking(p, d.Thinking)
	case d.Type == "signature_delta" && p.kind == "thinking":
		p.sig.WriteString(d.Signature)
	case d.Type == "input_json_delta" && p.kind == "tool_use":
		p.buf.WriteString(d.PartialJSON)
	}
	// Anything else (citations_delta, deltas of ignored blocks) is skipped.
	return nil
}

func (s *stream) appendText(p *part, t string) {
	if t != "" {
		p.buf.WriteString(t)
		s.emit(llm.Event{Type: llm.EventTextDelta, Text: t})
	}
}

func (s *stream) appendThinking(p *part, t string) {
	if t != "" {
		p.buf.WriteString(t)
		s.emit(llm.Event{Type: llm.EventThinkingDelta, Text: t})
	}
}

// addUsage keeps the largest value seen for each counter: message_start
// carries the input counts and message_delta cumulative totals, and either
// may omit a field.
func (s *stream) addUsage(u apiUsage) {
	s.usage.InputTokens = max(s.usage.InputTokens, u.InputTokens)
	s.usage.OutputTokens = max(s.usage.OutputTokens, u.OutputTokens)
	s.usage.CacheCreationInputTokens = max(s.usage.CacheCreationInputTokens, u.CacheCreationInputTokens)
	s.usage.CacheReadInputTokens = max(s.usage.CacheReadInputTokens, u.CacheReadInputTokens)
}

// apiError turns an in-stream error event into an *llm.APIError.
func (s *stream) apiError(e *apiError) error {
	if e == nil {
		e = &apiError{}
	}
	msg := strings.TrimSpace(e.Message)
	if e.Type != "" {
		msg = strings.TrimSpace(e.Type + ": " + msg)
	}
	if msg == "" {
		msg = "error event in stream"
	}
	retryable := false
	switch e.Type {
	case "overloaded_error", "api_error", "rate_limit_error", "timeout_error":
		retryable = true
	}
	return &llm.APIError{Provider: s.provider, Message: llm.Redact(msg, s.secret), Retryable: retryable}
}

// response assembles the final llm.Response from the parts, in the order
// the model produced them.
func (s *stream) response() *llm.Response {
	msg := llm.Message{Role: llm.RoleAssistant}
	calls := 0
	parts := s.parts
	if s.stop == "refusal" {
		// A safety classifier stopped the turn, possibly mid-output: the
		// API docs say to discard the partial output and never run that
		// turn's tools (a tool_use may even be cut off mid-input). The
		// agent runs whatever tool calls the message holds, so they are
		// removed here, along with thinking; the streamed text was already
		// shown, and the history keeps only a note.
		parts = nil
		note := "(the model declined to continue; its partial reply was discarded)"
		if s.category != "" {
			note = fmt.Sprintf("(the model declined to continue (refusal: %s); its partial reply was discarded)", s.category)
		}
		msg.Blocks = []llm.Block{{Type: llm.BlockText, Text: note}}
	}
	for _, p := range parts {
		switch p.kind {
		case "text":
			if p.buf.Len() > 0 {
				msg.Blocks = append(msg.Blocks, llm.Block{Type: llm.BlockText, Text: p.buf.String()})
			}
		case "thinking":
			// Kept even with empty text (the default "omitted" display): the
			// signature must go back to the API on the next call.
			b := llm.Block{Type: llm.BlockThinking, Text: p.buf.String()}
			if p.sig.Len() > 0 {
				b.Meta = map[string]string{metaSignature: p.sig.String()}
			}
			if b.Text != "" || b.Meta != nil {
				msg.Blocks = append(msg.Blocks, b)
			}
		case "redacted":
			if p.data != "" {
				msg.Blocks = append(msg.Blocks, llm.Block{Type: llm.BlockThinking,
					Meta: map[string]string{metaRedacted: p.data}})
			}
		case "tool_use":
			calls++
			msg.Blocks = append(msg.Blocks, toolCallBlock(p))
		}
	}
	stop := mapStop(s.stop)
	if calls > 0 {
		stop = llm.StopToolUse
	} else if stop == llm.StopToolUse {
		stop = llm.StopOther // only server-side tools ran: nothing for thane to do
	}
	u := s.usage
	return &llm.Response{
		Message:    msg,
		StopReason: stop,
		Usage: llm.Usage{
			// thane's convention (shared by every adapter): InputTokens is
			// the whole prompt. The API reports input_tokens without the
			// cached parts, so they are added back here; CacheReadTokens and
			// CacheWriteTokens are the parts of it read from / written to
			// the cache.
			InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CacheReadInputTokens,
			CacheWriteTokens: u.CacheCreationInputTokens,
		},
	}
}

// toolCallBlock finishes a tool_use part. Arguments arrive as pieces of a
// JSON string; no pieces means no arguments ({}). Unparsable arguments
// become {} with the raw text kept for the agent to report.
func toolCallBlock(p *part) llm.Block {
	b := llm.Block{Type: llm.BlockToolCall, ToolCallID: p.id, ToolName: p.name}
	raw := []byte(strings.TrimSpace(p.buf.String()))
	if len(raw) == 0 {
		raw = bytes.TrimSpace(p.input) // arguments given whole in content_block_start
	}
	input, ok := objectJSON(raw)
	b.ToolInput = input
	if !ok {
		b.Meta = map[string]string{metaRawArgs: string(raw)}
	}
	return b
}

var callSeq atomic.Uint64

// newCallID makes an id for a tool_use the server sent without one. It is
// random so ids stay unique across a whole (possibly resumed) history.
func newCallID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Not expected on supported systems; a counter keeps ids distinct.
		return "call_thane" + strconv.FormatUint(callSeq.Add(1), 10)
	}
	return "call_" + hex.EncodeToString(b[:])
}

func mapStop(r string) llm.StopReason {
	switch r {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens", "model_context_window_exceeded":
		return llm.StopMaxTokens
	}
	return llm.StopOther // refusal, pause_turn, unknown
}
