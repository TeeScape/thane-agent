package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Wire types for POST /chat/completions. Only the fields thane uses.

type chatRequest struct {
	Model               string         `json:"model"`
	Messages            []chatMessage  `json:"messages"`
	Tools               []chatTool     `json:"tools,omitempty"`
	Stream              bool           `json:"stream"`
	StreamOptions       *streamOptions `json:"stream_options,omitempty"`
	MaxCompletionTokens int            `json:"max_completion_tokens,omitempty"`
	MaxTokens           int            `json:"max_tokens,omitempty"`
	ReasoningEffort     string         `json:"reasoning_effort,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role string `json:"role"`
	// Content is a pointer so an assistant message that only calls tools
	// is sent with "content": null, as the API documents.
	Content *string `json:"content"`
	// ReasoningContent echoes DeepSeek-style reasoning back to the endpoint
	// that produced it (thinking mode with tools rejects a history without
	// it). Never set for other servers: see metaReasoningOrigin.
	ReasoningContent *string        `json:"reasoning_content,omitempty"`
	ToolCalls        []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"` // always "function"
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // a JSON object encoded as a string
}

type chatTool struct {
	Type     string       `json:"type"` // always "function"
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// buildRequest translates a provider-neutral request into the wire format.
func (p *provider) buildRequest(req llm.Request) chatRequest {
	model := p.Model() // read once: it also selects the reasoning to echo
	r := chatRequest{
		Model:           model,
		Messages:        convertMessages(p.systemRole, originOf(p.baseURL, model), req.System, req.Messages),
		Tools:           convertTools(req.Tools),
		Stream:          true,
		StreamOptions:   &streamOptions{IncludeUsage: true},
		ReasoningEffort: p.effort,
	}
	n := req.MaxTokens
	if n <= 0 {
		n = p.maxTokens
	}
	if n > 0 {
		if p.maxField == "max_tokens" {
			r.MaxTokens = n
		} else {
			r.MaxCompletionTokens = n
		}
	}
	return r
}

func convertTools(specs []llm.ToolSpec) []chatTool {
	var out []chatTool
	for _, s := range specs {
		params := s.Parameters
		if !present(params) {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, chatTool{Type: "function", Function: chatFunction{
			Name: s.Name, Description: s.Description, Parameters: params,
		}})
	}
	return out
}

// convertMessages builds the message list: the system prompt first, then
// the history. Tool results, which thane keeps inside user messages, become
// role "tool" messages placed before that message's own text. origin is
// the current endpoint and model (originOf): only reasoning they produced
// is echoed.
func convertMessages(systemRole, origin, system string, history []llm.Message) []chatMessage {
	out := []chatMessage{} // never null on the wire
	if strings.TrimSpace(system) != "" {
		out = append(out, textMessage(systemRole, system))
	}
	for _, m := range normalize(history, origin) {
		if m.Role == llm.RoleAssistant {
			out = append(out, assistantMessage(m))
		} else {
			out = append(out, userMessages(m)...)
		}
	}
	return out
}

// normalize makes a history (possibly written by another provider) fit
// Chat Completions: it drops thinking blocks (except reasoning_content this
// same endpoint produced, see metaReasoningOrigin), blank text, blocks in
// the wrong role, and messages left with nothing but reasoning, then merges
// consecutive messages of the same role (strict compatible servers want
// user/assistant alternation). The input is not modified.
func normalize(history []llm.Message, origin string) []llm.Message {
	var out []llm.Message
	for _, m := range history {
		role := llm.RoleUser
		if m.Role == llm.RoleAssistant {
			role = llm.RoleAssistant
		}
		var blocks []llm.Block
		content := false // reasoning alone does not make a message worth sending
		for _, b := range m.Blocks {
			switch {
			case b.Type == llm.BlockText && strings.TrimSpace(b.Text) != "",
				b.Type == llm.BlockToolCall && role == llm.RoleAssistant,
				b.Type == llm.BlockToolResult && role == llm.RoleUser:
				blocks = append(blocks, b)
				content = true
			case echoReasoning(b, role, origin):
				blocks = append(blocks, b)
			}
		}
		if !content {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			// out[n-1].Blocks was built here, so appending cannot touch
			// the caller's history.
			out[n-1].Blocks = append(out[n-1].Blocks, blocks...)
			continue
		}
		out = append(out, llm.Message{Role: role, Blocks: blocks})
	}
	return out
}

// echoReasoning reports whether b is reasoning_content that origin itself
// produced, to be sent back to it. Thinking from other endpoints or
// providers, and OpenRouter-style "reasoning", is never sent.
func echoReasoning(b llm.Block, role llm.Role, origin string) bool {
	return b.Type == llm.BlockThinking && role == llm.RoleAssistant && b.Text != "" &&
		origin != "" && b.Meta[metaReasoningOrigin] == origin
}

func assistantMessage(m llm.Message) chatMessage {
	msg := chatMessage{Role: "assistant"}
	var texts []string
	var reasoning strings.Builder
	for _, b := range m.Blocks {
		switch b.Type {
		case llm.BlockThinking:
			// normalize kept only blocks to echo. Joined in order and
			// untrimmed: the server sent them as one reasoning_content
			// stream (merged messages simply follow each other).
			reasoning.WriteString(b.Text)
		case llm.BlockText:
			texts = append(texts, b.Text)
		case llm.BlockToolCall:
			msg.ToolCalls = append(msg.ToolCalls, chatToolCall{
				ID:   wireID(b.ToolCallID),
				Type: "function",
				Function: chatFunctionCall{
					Name:      b.ToolName,
					Arguments: string(objectOrEmpty(b.ToolInput)),
				},
			})
		}
	}
	if len(texts) > 0 {
		s := strings.Join(texts, "\n\n")
		msg.Content = &s
	}
	if reasoning.Len() > 0 {
		msg.ReasoningContent = ptr(reasoning.String())
	}
	return msg
}

func userMessages(m llm.Message) []chatMessage {
	var out []chatMessage
	var texts []string
	for _, b := range m.Blocks {
		switch b.Type {
		case llm.BlockToolResult:
			out = append(out, chatMessage{
				Role:       "tool",
				ToolCallID: wireID(b.ToolCallID),
				Content:    ptr(toolContent(b)),
			})
		case llm.BlockText:
			texts = append(texts, b.Text)
		}
	}
	if len(texts) > 0 {
		out = append(out, textMessage("user", strings.Join(texts, "\n\n")))
	}
	return out
}

// toolContent is the text of a tool message. Chat Completions has no error
// flag for tool results, so failures are marked in the text.
func toolContent(b llm.Block) string {
	s := b.ToolOutput
	if strings.TrimSpace(s) == "" {
		s = "(no output)"
	}
	if b.IsError && !strings.HasPrefix(strings.ToLower(s), "error") {
		s = "Error: " + s
	}
	return s
}

func textMessage(role, text string) chatMessage {
	return chatMessage{Role: role, Content: ptr(text)}
}

func ptr(s string) *string { return &s }

// parseObject returns raw compacted when it is a JSON object, "{}" when it
// is blank, and ok=false otherwise.
func parseObject(raw string) (json.RawMessage, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return json.RawMessage("{}"), true
	}
	var buf bytes.Buffer
	if s[0] != '{' || json.Compact(&buf, []byte(s)) != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// objectOrEmpty returns raw compacted if it is a JSON object, else "{}".
func objectOrEmpty(raw json.RawMessage) json.RawMessage {
	if obj, ok := parseObject(string(raw)); ok {
		return obj
	}
	return json.RawMessage("{}")
}

// wireID returns a tool call id OpenAI accepts. OpenAI has been seen to
// reject ids longer than 40 characters ("string too long. Expected a string
// with maximum length 40"; the API reference does not state the limit),
// while thane ids from other providers can be up to 64. Valid ids pass
// unchanged; others map to a stand-in derived from their hash, so a call
// and its result, converted separately, still carry the same id.
func wireID(id string) string { return stableID(id, 40) }

// stableID returns id when it is 1..max characters of [A-Za-z0-9_-], else
// "call_" + 32 hex digits of its SHA-256 (37 characters, valid either way).
func stableID(id string, max int) string {
	ok := id != "" && len(id) <= max
	for i := 0; ok && i < len(id); i++ {
		c := id[i]
		ok = c == '_' || c == '-' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
	}
	if ok {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "call_" + hex.EncodeToString(sum[:16])
}
