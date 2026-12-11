package ollama

import (
	"encoding/json"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Wire types of POST /api/chat (only the fields thane uses).

type chatRequest struct {
	Model    string         `json:"model"`
	Messages []message      `json:"messages"`
	Tools    []tool         `json:"tools,omitempty"`
	Stream   bool           `json:"stream"`
	Think    any            `json:"think,omitempty"` // false is sent: it switches thinking off
	Options  map[string]any `json:"options"`
}

type message struct {
	Role       string     `json:"role"` // system, user, assistant, tool
	Content    string     `json:"content"`
	Thinking   string     `json:"thinking,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`    // on tool results
	ToolCallID string     `json:"tool_call_id,omitempty"` // on tool results
}

type toolCall struct {
	ID       string       `json:"id,omitempty"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"` // a JSON object
}

type tool struct {
	Type     string   `json:"type"` // always "function"
	Function toolSpec `json:"function"`
}

type toolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// chatRequest builds the request body for one call.
func (p *provider) chatRequest(model string, req llm.Request) chatRequest {
	opts := map[string]any{"num_ctx": p.numCtx}
	if req.MaxTokens > 0 {
		opts["num_predict"] = req.MaxTokens
	} else if p.maxTokens > 0 {
		opts["num_predict"] = p.maxTokens
	}
	cr := chatRequest{
		Model:    model,
		Messages: convertMessages(req.System, req.Messages),
		Stream:   true,
		Think:    p.think,
		Options:  opts,
	}
	for _, t := range req.Tools {
		params := t.Parameters
		if !isObject(params) {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		cr.Tools = append(cr.Tools, tool{Type: "function",
			Function: toolSpec{Name: t.Name, Description: t.Description, Parameters: params}})
	}
	return cr
}

// convertMessages turns the provider-neutral history (possibly written by
// another provider) into Ollama messages:
//   - the system prompt becomes a leading system message;
//   - tool results (carried in user messages) become role "tool" messages,
//     placed before the user text of the same message;
//   - thinking is sent back only when this adapter produced it;
//   - empty texts are dropped and consecutive user (or assistant) messages
//     are merged, so roles stay tidy for the model's chat template.
func convertMessages(system string, history []llm.Message) []message {
	var out []message
	if strings.TrimSpace(system) != "" {
		out = append(out, message{Role: "system", Content: system})
	}
	// Tool results normally carry their tool's name; fall back to the name
	// of the matching call for histories that lack it.
	names := map[string]string{}
	for _, m := range history {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolCall && b.ToolCallID != "" {
				names[b.ToolCallID] = b.ToolName
			}
		}
	}
	for _, m := range history {
		if m.Role == llm.RoleAssistant {
			out = appendMessage(out, assistantMessage(m))
			continue
		}
		var text []string
		for _, b := range m.Blocks {
			switch b.Type {
			case llm.BlockToolResult:
				out = append(out, toolResult(b, names))
			case llm.BlockText:
				if strings.TrimSpace(b.Text) != "" {
					text = append(text, b.Text)
				}
			}
		}
		out = appendMessage(out, message{Role: "user", Content: strings.Join(text, "\n\n")})
	}
	return out
}

func assistantMessage(m llm.Message) message {
	msg := message{Role: "assistant"}
	var text, thinking []string
	for _, b := range m.Blocks {
		switch b.Type {
		case llm.BlockText:
			if strings.TrimSpace(b.Text) != "" {
				text = append(text, b.Text)
			}
		case llm.BlockThinking:
			if b.Meta[metaThinking] == "1" && strings.TrimSpace(b.Text) != "" {
				thinking = append(thinking, b.Text)
			}
		case llm.BlockToolCall:
			args := b.ToolInput
			if !isObject(args) {
				args = json.RawMessage(`{}`)
			}
			msg.ToolCalls = append(msg.ToolCalls, toolCall{ID: b.ToolCallID,
				Function: toolFunction{Name: b.ToolName, Arguments: args}})
		}
	}
	msg.Content = strings.Join(text, "\n\n")
	msg.Thinking = strings.Join(thinking, "\n\n")
	return msg
}

func toolResult(b llm.Block, names map[string]string) message {
	name := b.ToolName
	if name == "" {
		name = names[b.ToolCallID]
	}
	content := b.ToolOutput
	if strings.TrimSpace(content) == "" {
		content = "(no output)"
	}
	if b.IsError {
		// Ollama has no error flag on tool messages.
		content = "Error: " + content
	}
	return message{Role: "tool", Content: content, ToolName: name, ToolCallID: b.ToolCallID}
}

// appendMessage appends m, dropping it when empty and merging it into the
// previous message when both are user or both are assistant messages.
func appendMessage(out []message, m message) []message {
	if m.Content == "" && m.Thinking == "" && len(m.ToolCalls) == 0 {
		return out
	}
	if n := len(out); n > 0 && out[n-1].Role == m.Role && (m.Role == "user" || m.Role == "assistant") {
		prev := &out[n-1]
		prev.Content = joinNonEmpty(prev.Content, m.Content)
		prev.Thinking = joinNonEmpty(prev.Thinking, m.Thinking)
		prev.ToolCalls = append(prev.ToolCalls, m.ToolCalls...)
		return out
	}
	return append(out, m)
}

func joinNonEmpty(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "\n\n" + b
}

// isObject reports whether raw is a valid JSON object.
func isObject(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return strings.HasPrefix(t, "{") && json.Valid([]byte(t))
}
