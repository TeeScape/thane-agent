package openai

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// maxResponseBytes bounds the text, reasoning and tool arguments one
// response may accumulate (far above any real max_tokens), so a broken or
// hostile endpoint cannot exhaust memory with an endless stream.
const maxResponseBytes = 64 << 20

// partOverhead is charged against maxResponseBytes for every new block, so a
// stream of empty tool-call deltas with fresh indexes is bounded too.
const partOverhead = 256

// errTooLarge stops llm.ReadSSE once a response passes its size limit.
var errTooLarge = errors.New("response too large")

// metaReasoningOrigin marks a thinking block assembled only from
// delta.reasoning_content; its value identifies the endpoint and model (see
// originOf). DeepSeek-style servers in thinking mode require that text back
// as reasoning_content on later requests, so it is echoed, but only to the
// endpoint and model that produced it: a strict server (api.openai.com) may
// reject the unknown field after a provider or model switch or a resume.
const metaReasoningOrigin = "openai.reasoning_origin"

// chunk is one "chat.completion.chunk" (or an error object) from the stream.
type chunk struct {
	Choices []struct {
		Index        int    `json:"index"`
		Delta        delta  `json:"delta"`
		FinishReason string `json:"finish_reason"` // null until the last chunk
	} `json:"choices"`
	// Usage arrives in a final chunk with empty choices when
	// stream_options.include_usage is set.
	Usage *usage          `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type delta struct {
	Content string `json:"content"`
	Refusal string `json:"refusal"`
	// Reasoning text from compatible servers: reasoning_content (vLLM,
	// DeepSeek-style) or reasoning (OpenRouter). OpenAI itself sends none.
	// Raw, so an unexpected shape is ignored instead of failing the chunk.
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	Reasoning        json.RawMessage `json:"reasoning"`
	ToolCalls        []toolCallDelta `json:"tool_calls"`
}

type toolCallDelta struct {
	Index    *int   `json:"index"` // nil when a server omits it
	ID       string `json:"id"`
	Function struct {
		Name string `json:"name"`
		// A string piece at OpenAI; a whole object at some servers.
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// part is one output block being assembled: text, thinking, or a tool call
// (whose text holds the arguments received so far).
type part struct {
	typ     llm.BlockType
	text    strings.Builder
	id      string
	name    string
	idGiven bool // id came from the server, not newCallID
	started bool // EventToolCallStart was sent
	// Where the text of a thinking block came from: reasoning_content
	// (DeepSeek-style, echoed back) and/or reasoning (OpenRouter, never
	// echoed).
	fromRC, fromOther bool
}

// assembler turns chunks into events and, at the end, an llm.Response.
type assembler struct {
	onEvent  func(llm.Event)
	parts    []*part       // in the order the model produced them
	byIndex  map[int]*part // tool calls by their stream index
	lastCall *part
	finish   string
	usage    *usage
	// origin identifies the endpoint and model (originOf); "" = do not
	// mark reasoning for echoing.
	origin string
	size   int // bytes accumulated so far, see maxResponseBytes
	limit  int // maxResponseBytes; tests lower it
}

func newAssembler(onEvent func(llm.Event), origin string) *assembler {
	return &assembler{onEvent: onEvent, byIndex: map[int]*part{}, origin: origin, limit: maxResponseBytes}
}

// add merges one chunk. It returns errTooLarge once the response has grown
// past the limit; the caller stops reading.
func (a *assembler) add(c *chunk) error {
	if c.Usage != nil {
		a.usage = c.Usage // the last one wins (some servers repeat it)
	}
	for i := range c.Choices {
		ch := &c.Choices[i]
		if ch.Index != 0 { // thane asks for one choice
			continue
		}
		d := &ch.Delta
		// Some servers send the same reasoning under both names.
		if r := jsonString(d.ReasoningContent); r != "" {
			if p := a.text(llm.BlockThinking, r); p != nil {
				p.fromRC = true
			}
		} else if p := a.text(llm.BlockThinking, jsonString(d.Reasoning)); p != nil {
			p.fromOther = true
		}
		a.text(llm.BlockText, d.Content)
		a.text(llm.BlockText, d.Refusal) // a refusal is shown as answer text
		if a.size > a.limit {
			return errTooLarge
		}
		for _, tc := range d.ToolCalls {
			a.toolCall(tc)
			// Checked per call: one chunk may list a huge number of them.
			if a.size > a.limit {
				return errTooLarge
			}
		}
		if ch.FinishReason != "" {
			a.finish = ch.FinishReason
		}
	}
	return nil
}

// text appends s to the current text or thinking block (starting a new one
// when the previous block is of another kind), emits it, and returns the
// block (nil when s is empty).
func (a *assembler) text(typ llm.BlockType, s string) *part {
	if s == "" {
		return nil
	}
	var cur *part
	if n := len(a.parts); n > 0 && a.parts[n-1].typ == typ {
		cur = a.parts[n-1]
	} else {
		cur = &part{typ: typ}
		a.parts = append(a.parts, cur)
		a.size += partOverhead
	}
	a.size += len(s)
	cur.text.WriteString(s)
	ev := llm.EventTextDelta
	if typ == llm.BlockThinking {
		ev = llm.EventThinkingDelta
	}
	a.onEvent(llm.Event{Type: ev, Text: s})
	return cur
}

// toolCall merges one tool_calls[] delta. OpenAI sends id and name in the
// first delta of each call (by index) and the arguments in pieces after.
func (a *assembler) toolCall(d toolCallDelta) {
	var c *part
	if d.Index != nil {
		c = a.byIndex[*d.Index]
	} else {
		c = a.lastCall // no index: continue the previous call
	}
	// A different server-given id at the same position is a new call (some
	// servers omit the index or reuse it for parallel calls).
	if c == nil || (d.ID != "" && c.idGiven && d.ID != c.id) {
		c = &part{typ: llm.BlockToolCall}
		a.parts = append(a.parts, c)
		a.size += partOverhead
		if d.Index != nil {
			a.byIndex[*d.Index] = c
		}
	}
	a.lastCall = c
	if d.ID != "" && !c.idGiven {
		c.id, c.idGiven = d.ID, true
		a.size += len(d.ID)
	}
	if c.name == "" {
		c.name = d.Function.Name
		a.size += len(c.name)
	}
	args := argumentsText(d.Function.Arguments)
	a.size += len(args)
	c.text.WriteString(args)
	if !c.started && c.name != "" {
		c.started = true
		if c.id == "" {
			c.id = newCallID()
		}
		a.onEvent(llm.Event{Type: llm.EventToolCallStart, ToolName: c.name, ToolCallID: safeID(c.id)})
	}
}

// response assembles the final message once [DONE] arrived.
func (a *assembler) response() *llm.Response {
	msg := llm.Message{Role: llm.RoleAssistant}
	calls := 0
	// A content filter stopped the turn, possibly mid-output (a gateway in
	// front of an Anthropic model may report its mid-stream refusal as
	// content_filter or refusal, and the Anthropic docs say never to run
	// that turn's tools; a call may even be cut off mid-arguments). The agent
	// runs whatever calls the message holds, so they are left out here,
	// which also keeps the history free of calls without results. The text
	// already shown stays, followed by a note.
	filtered := a.finish == "content_filter" || a.finish == "refusal"
	dropped := 0
	for _, p := range a.parts {
		if p.typ == llm.BlockToolCall && filtered {
			dropped++
			continue
		}
		if p.typ != llm.BlockToolCall {
			b := llm.Block{Type: p.typ, Text: p.text.String()}
			// Only reasoning that came entirely from reasoning_content is
			// marked for echoing; OpenRouter's "reasoning" never is.
			if p.typ == llm.BlockThinking && p.fromRC && !p.fromOther && a.origin != "" {
				b.Meta = map[string]string{metaReasoningOrigin: a.origin}
			}
			msg.Blocks = append(msg.Blocks, b)
			continue
		}
		calls++
		if p.id == "" {
			p.id = newCallID()
		}
		b := llm.Block{Type: llm.BlockToolCall, ToolCallID: safeID(p.id), ToolName: p.name}
		raw := p.text.String()
		if obj, ok := parseObject(raw); ok {
			b.ToolInput = obj
		} else {
			// The agent tells the model its arguments were not valid JSON.
			b.ToolInput = json.RawMessage("{}")
			b.Meta = map[string]string{"raw_arguments": raw}
		}
		msg.Blocks = append(msg.Blocks, b)
	}
	if dropped > 0 {
		msg.Blocks = append(msg.Blocks, llm.Block{Type: llm.BlockText,
			Text: "(the response was stopped by a content filter; its tool calls were not run)"})
	}

	stop := stopReason(a.finish)
	if calls > 0 {
		stop = llm.StopToolUse
	} else if stop == llm.StopToolUse {
		stop = llm.StopOther // "tool_calls" without any call
	}

	var u llm.Usage
	if a.usage != nil {
		// thane's convention (shared by every adapter): InputTokens is the
		// whole prompt, cached part included, which is what prompt_tokens
		// reports; CacheReadTokens is the cached part of it.
		// Clamping guards against nonsense counts from compatible servers.
		prompt := max(a.usage.PromptTokens, 0)
		cached := min(max(a.usage.PromptTokensDetails.CachedTokens, 0), prompt)
		u = llm.Usage{
			InputTokens:     prompt,
			OutputTokens:    max(a.usage.CompletionTokens, 0),
			CacheReadTokens: cached,
		}
	}
	return &llm.Response{Message: msg, StopReason: stop, Usage: u}
}

func stopReason(finish string) llm.StopReason {
	switch finish {
	case "stop", "": // "" = a compatible server that sent no reason
		return llm.StopEndTurn
	case "length":
		return llm.StopMaxTokens
	case "tool_calls", "function_call":
		return llm.StopToolUse
	}
	return llm.StopOther // content_filter, ...
}

// jsonString returns raw's value when it is a JSON string, else "".
func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// argumentsText returns a piece of tool arguments: the string's value at
// OpenAI, or the raw JSON when a server sent the arguments as an object.
func argumentsText(raw json.RawMessage) string {
	if !present(raw) {
		return ""
	}
	if raw[0] == '"' {
		return jsonString(raw)
	}
	return string(raw)
}

// safeID keeps server-given ids that satisfy the llm.Block contract
// (^[A-Za-z0-9_-]{1,64}$) and maps anything else to a stable stand-in.
func safeID(id string) string { return stableID(id, 64) }

var callSeq atomic.Uint64

// newCallID makes an id for a tool call the server sent without one. It is
// random so ids stay unique across a whole (possibly resumed) history.
func newCallID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Not expected on supported systems; a counter keeps ids distinct.
		return "call_" + strconv.FormatUint(callSeq.Add(1), 10)
	}
	return "call_" + hex.EncodeToString(b[:])
}
