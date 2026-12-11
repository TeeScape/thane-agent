package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// metaSignature is the Block.Meta key holding a part's thought signature.
const metaSignature = "gemini.thought_signature"

// dummySignature is the value Google documents for function calls that
// Gemini did not produce itself (history from another provider, or from a
// model that sends no signatures). Gemini 3 rejects a model turn whose
// first function call has no signature at all.
const dummySignature = "skip_thought_signature_validator"

// Wire types. Only the fields thane uses are declared.

type request struct {
	SystemInstruction *content          `json:"systemInstruction,omitempty"`
	Contents          []content         `json:"contents"`
	Tools             []tool            `json:"tools,omitempty"`
	GenerationConfig  *generationConfig `json:"generationConfig,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text             string            `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
}

type functionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type functionResponse struct {
	ID       string            `json:"id,omitempty"`
	Name     string            `json:"name"`
	Response map[string]string `json:"response"`
}

type tool struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// ParametersJSONSchema is plain JSON Schema (the API's alternative to
	// its OpenAPI-style "parameters" field).
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

type generationConfig struct {
	MaxOutputTokens int             `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"` // pointer: 0 means "off"
}

// errNoMessages is returned when a request has nothing to send.
var errNoMessages = errors.New("gemini: request has no messages")

// buildRequest turns an llm.Request into the wire request.
func (p *Provider) buildRequest(req llm.Request) (*request, error) {
	contents := convertMessages(req.Messages)
	if len(contents) == 0 {
		return nil, errNoMessages
	}
	out := &request{Contents: contents}
	if strings.TrimSpace(req.System) != "" {
		out.SystemInstruction = &content{Parts: []part{{Text: req.System}}}
	}
	if len(req.Tools) > 0 {
		decls := make([]functionDeclaration, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema, err := toolSchema(t.Parameters)
			if err != nil {
				return nil, fmt.Errorf("gemini: tool %s: %v", t.Name, err)
			}
			decls = append(decls, functionDeclaration{Name: t.Name, Description: t.Description, ParametersJSONSchema: schema})
		}
		out.Tools = []tool{{FunctionDeclarations: decls}}
	}
	gc := &generationConfig{MaxOutputTokens: p.maxTokens, ThinkingConfig: p.thinking}
	if req.MaxTokens > 0 {
		gc.MaxOutputTokens = req.MaxTokens
	}
	if gc.MaxOutputTokens > 0 || gc.ThinkingConfig != nil {
		out.GenerationConfig = gc
	}
	return out, nil
}

// convertMessages maps the history to Gemini contents (roles "user" and
// "model"). The history may come from another provider: thinking blocks
// without a Gemini signature and Meta keys of other providers are dropped,
// empty texts are skipped, and consecutive messages of the same role are
// merged.
func convertMessages(msgs []llm.Message) []content {
	var out []content
	var prevCalls map[string]string // tool call id -> name, from the last assistant message
	for _, m := range msgs {
		var c content
		switch m.Role {
		case llm.RoleAssistant:
			c = modelContent(m)
			prevCalls = map[string]string{}
			for _, b := range m.Blocks {
				if b.Type == llm.BlockToolCall {
					prevCalls[b.ToolCallID] = b.ToolName
				}
			}
		case llm.RoleUser:
			c = userContent(m, prevCalls)
		default:
			continue
		}
		if len(c.Parts) == 0 {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Role == c.Role {
			out[n-1].Parts = append(out[n-1].Parts, c.Parts...)
			continue
		}
		out = append(out, c)
	}
	for i := range out {
		if out[i].Role == "model" {
			signFirstCall(out[i].Parts)
		}
	}
	return out
}

// modelContent converts an assistant message.
func modelContent(m llm.Message) content {
	c := content{Role: "model"}
	for _, b := range m.Blocks {
		sig := b.Meta[metaSignature]
		switch b.Type {
		case llm.BlockText:
			// Empty texts are never sent, not even with a signature: only
			// function calls need theirs, for other parts it is optional.
			if b.Text != "" {
				c.Parts = append(c.Parts, part{Text: b.Text, ThoughtSignature: sig})
			}
		case llm.BlockThinking:
			// Only thoughts carrying a Gemini signature are sent back.
			// Unsigned thought summaries and other providers' thinking are
			// dropped.
			if sig != "" && b.Text != "" {
				c.Parts = append(c.Parts, part{Text: b.Text, Thought: true, ThoughtSignature: sig})
			}
		case llm.BlockToolCall:
			c.Parts = append(c.Parts, part{
				FunctionCall:     &functionCall{ID: b.ToolCallID, Name: b.ToolName, Args: argsObject(b.ToolInput)},
				ThoughtSignature: sig,
			})
		}
	}
	return c
}

// userContent converts a user message. Function responses go first, in
// the order the agent stored them (the order of the calls), so that they
// directly follow the model turn that made the calls.
func userContent(m llm.Message, calls map[string]string) content {
	c := content{Role: "user"}
	var texts []part
	for _, b := range m.Blocks {
		switch b.Type {
		case llm.BlockText:
			if b.Text != "" {
				texts = append(texts, part{Text: b.Text})
			}
		case llm.BlockToolResult:
			name := calls[b.ToolCallID]
			if name == "" {
				name = b.ToolName
			}
			if name == "" {
				name = "unknown"
			}
			key := "output"
			if b.IsError {
				key = "error"
			}
			c.Parts = append(c.Parts, part{FunctionResponse: &functionResponse{
				ID:       b.ToolCallID,
				Name:     name,
				Response: map[string]string{key: b.ToolOutput},
			}})
		}
	}
	c.Parts = append(c.Parts, texts...)
	return c
}

// signFirstCall gives the first function call of a model turn the
// documented placeholder signature when it has none (calls made by another
// provider or by a model that sends no signatures). Later calls of the same
// turn are left alone, as Gemini itself signs only the first one.
func signFirstCall(parts []part) {
	for i := range parts {
		if parts[i].FunctionCall != nil {
			if parts[i].ThoughtSignature == "" {
				parts[i].ThoughtSignature = dummySignature
			}
			return
		}
	}
}

// argsObject returns raw if it is a JSON object, else {}.
func argsObject(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		return trimmed
	}
	return json.RawMessage("{}")
}

// schemaKeywords are the JSON Schema keywords passed to Gemini. Anything
// else ($schema, $id, default, examples, oneOf, allOf, not, ...) is dropped,
// recursively, because Gemini supports only a subset of JSON Schema.
var schemaKeywords = map[string]bool{
	"type": true, "title": true, "description": true, "enum": true, "format": true,
	"properties": true, "required": true, "additionalProperties": true,
	"items": true, "prefixItems": true, "minItems": true, "maxItems": true,
	"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
	"pattern": true, "anyOf": true, "$ref": true, "$defs": true,
}

// toolSchema cleans a tool's parameter schema. It returns nil (no
// parameters) for an empty schema or an object schema without properties,
// which Gemini does not need.
func toolSchema(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, fmt.Errorf("parameters must be a JSON object: %v", err)
	}
	clean, _ := cleanSchema(root).(map[string]any)
	if props, _ := clean["properties"].(map[string]any); len(props) == 0 {
		return nil, nil
	}
	return json.Marshal(clean)
}

// cleanSchema keeps only schemaKeywords in a schema node and its
// sub-schemas. Non-object nodes (e.g. the schema "true") are kept as is.
func cleanSchema(node any) any {
	obj, ok := node.(map[string]any)
	if !ok {
		return node
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		if !schemaKeywords[k] {
			continue
		}
		switch k {
		case "properties", "$defs":
			// A map of name -> schema: the names are not keywords.
			if named, ok := v.(map[string]any); ok {
				m := make(map[string]any, len(named))
				for name, sub := range named {
					m[name] = cleanSchema(sub)
				}
				v = m
			}
		case "items", "additionalProperties":
			v = cleanSchema(v)
		case "anyOf", "prefixItems":
			if list, ok := v.([]any); ok {
				l := make([]any, len(list))
				for i, sub := range list {
					l[i] = cleanSchema(sub)
				}
				v = l
			}
		}
		out[k] = v
	}
	return out
}
