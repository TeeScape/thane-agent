// Package llm holds the provider-neutral conversation model shared by every
// provider adapter, the agent loop and the UI. It has no third-party
// dependencies and must stay that way.
package llm

import (
	"context"
	"encoding/json"
	"net/http"
)

// Role is the author of a message. Tool results travel inside user-role
// messages (the way the Anthropic API models them); each provider adapter
// translates that into its own wire format.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockType is the kind of content a Block carries.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockThinking   BlockType = "thinking"
	BlockToolCall   BlockType = "tool_call"
	BlockToolResult BlockType = "tool_result"
)

// Block is one piece of message content.
//
// Invariants kept by the agent loop:
//   - tool_call blocks appear only in assistant messages;
//   - every tool_call is answered by exactly one tool_result with the same
//     ToolCallID in the very next (user) message;
//   - ToolCallID matches ^[A-Za-z0-9_-]{1,64}$ (adapters that receive no id
//     from the API must generate one in that form, e.g. "call_3").
type Block struct {
	Type BlockType `json:"type"`

	// Text holds the text of text and thinking blocks.
	Text string `json:"text,omitempty"`

	// ToolCallID and ToolName are set on tool_call and tool_result blocks.
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`

	// ToolInput is the JSON object of arguments of a tool_call. Adapters
	// must always store a valid JSON object here ("{}" when empty or when the
	// model sent unparsable arguments; in the latter case keep the raw text
	// under Meta["raw_arguments"] so the agent can report it).
	ToolInput json.RawMessage `json:"tool_input,omitempty"`

	// ToolOutput and IsError are set on tool_result blocks.
	ToolOutput string `json:"tool_output,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`

	// Meta carries opaque provider data that must be echoed back verbatim to
	// the provider that produced it (Anthropic thinking signatures, Gemini
	// thought signatures, ...). Keys are namespaced by provider type, e.g.
	// "anthropic.signature", "gemini.thought_signature". Adapters must ignore
	// keys from other namespaces.
	Meta map[string]string `json:"meta,omitempty"`
}

// Message is one turn of the conversation.
type Message struct {
	Role   Role    `json:"role"`
	Blocks []Block `json:"blocks"`
}

// Text concatenates the text blocks of m.
func (m Message) Text() string {
	var s string
	for _, b := range m.Blocks {
		if b.Type == BlockText {
			s += b.Text
		}
	}
	return s
}

// ToolCalls returns the tool_call blocks of m, in order.
func (m Message) ToolCalls() []Block {
	var out []Block
	for _, b := range m.Blocks {
		if b.Type == BlockToolCall {
			out = append(out, b)
		}
	}
	return out
}

// UserText builds a plain user message.
func UserText(s string) Message {
	return Message{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: s}}}
}

// ToolSpec describes a tool to the model. Parameters is a JSON Schema
// object. To stay portable across providers (Gemini accepts only an
// OpenAPI subset) tool schemas use only: type object/string/integer/
// boolean/array, properties, required, items, description, enum.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Request is one model call.
type Request struct {
	System    string
	Messages  []Message
	Tools     []ToolSpec
	MaxTokens int // 0 = adapter default
}

// StopReason says why the model stopped.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopOther     StopReason = "other"
)

// Usage counts tokens for one call (or, summed, for a session).
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// Add returns u+v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + v.InputTokens,
		OutputTokens:     u.OutputTokens + v.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + v.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + v.CacheWriteTokens,
	}
}

// Response is the assembled result of one call. Message.Role is assistant
// and its blocks are in the order the model produced them. When the model
// asked for tools, StopReason is StopToolUse (adapters must set it whenever
// the message contains tool_call blocks, whatever the API reported).
type Response struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
}

// EventType is the kind of a streaming Event.
type EventType int

const (
	EventTextDelta     EventType = iota // Text: a piece of visible answer text
	EventThinkingDelta                  // Text: a piece of reasoning text
	EventToolCallStart                  // ToolName, ToolCallID: the model began a tool call
	EventInfo                           // Text: adapter status (retrying, waiting, ...)
)

// Event is one streaming update. Events are delivered synchronously on the
// goroutine that called Stream, in order.
type Event struct {
	Type       EventType
	Text       string
	ToolName   string
	ToolCallID string
}

// Provider is one configured model endpoint.
type Provider interface {
	// Name is the configured name (the key in the config file).
	Name() string
	// Type is the adapter type: openai, anthropic, gemini, ollama, claude-cli.
	Type() string
	Model() string
	SetModel(model string)
	// Stream performs one model call, delivering events to onEvent (which may
	// be nil) and returning the assembled response. It must return promptly
	// with ctx.Err() (possibly wrapped) when ctx is cancelled. On error the
	// returned *Response is nil.
	Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error)
}

// ModelLister is implemented by providers that can list their models.
type ModelLister interface {
	ListModels(ctx context.Context) ([]string, error)
}

// ProviderConfig is everything an adapter constructor needs. It is built by
// the config package; APIKey is already resolved and must never be logged,
// printed or included in an error message.
type ProviderConfig struct {
	Name          string
	Type          string
	Model         string
	BaseURL       string // "" = adapter default
	APIKey        string
	MaxTokens     int // 0 = adapter default
	ContextWindow int // tokens; 0 = unknown
	// Extra holds adapter-specific options (documented per adapter), e.g.
	// "reasoning_effort", "thinking_budget", "claude_bin".
	Extra map[string]string
	// HTTPClient overrides the HTTP client (tests). nil = NewHTTPClient().
	HTTPClient *http.Client
}
