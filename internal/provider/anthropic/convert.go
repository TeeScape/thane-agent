package anthropic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Meta keys this adapter reads and writes on llm.Block. Keys of other
// providers are ignored.
const (
	metaSignature = "anthropic.signature" // signature of a thinking block
	metaRedacted  = "anthropic.redacted"  // data of a redacted_thinking block
	metaRawArgs   = "raw_arguments"       // unparsable tool input, for the agent
)

// placeholderFirstUser is sent when a (foreign or edited) history starts with
// an assistant turn: the Messages API expects the first message to be the
// user's.
const placeholderFirstUser = "(continuing an earlier conversation)"

// ---- wire types for the request body (only the fields thane uses) ----

type cacheControl struct {
	Type string `json:"type"`
}

type apiRequest struct {
	Model        string           `json:"model"`
	MaxTokens    int              `json:"max_tokens"`
	System       []apiBlock       `json:"system,omitempty"`
	Messages     []apiMessage     `json:"messages"`
	Tools        []apiTool        `json:"tools,omitempty"`
	Thinking     *apiThinking     `json:"thinking,omitempty"`
	OutputConfig *apiOutputConfig `json:"output_config,omitempty"`
	Stream       bool             `json:"stream"`
}

type apiThinking struct {
	Type         string `json:"type"`
	Display      string `json:"display,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type apiOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type apiTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
}

type apiMessage struct {
	Role    string     `json:"role"`
	Content []apiBlock `json:"content"`
}

// apiBlock is one content block. Which fields are set depends on Type:
// text {text}, tool_use {id,name,input}, tool_result {tool_use_id,content,
// is_error}, thinking {thinking,signature}, redacted_thinking {data}.
type apiBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	// Thinking is a pointer so that an empty thinking text (the default
	// "omitted" display) is still sent as "thinking": "".
	Thinking     *string       `json:"thinking,omitempty"`
	Signature    string        `json:"signature,omitempty"`
	Data         string        `json:"data,omitempty"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

// built is a request body ready to send.
type built struct {
	body     []byte
	betas    []string // values for the anthropic-beta header
	thinking int      // thinking blocks echoed back from the history
}

// buildRequest turns an llm.Request into the JSON body of POST /v1/messages.
// skip, when non-nil, drops thinking blocks the API rejected earlier.
func buildRequest(model string, maxTokens int, o options, req llm.Request, skip func(llm.Block) bool) (built, error) {
	msgs, thinking := convertMessages(req.Messages, skip)
	if len(msgs) == 0 {
		return built{}, fmt.Errorf("anthropic: the request has no messages to send")
	}
	r := apiRequest{
		Model:     model,
		MaxTokens: maxTokens,
		Messages:  msgs,
		Stream:    true,
	}
	if strings.TrimSpace(req.System) != "" {
		r.System = []apiBlock{{Type: "text", Text: req.System}}
	}
	for _, t := range req.Tools {
		schema := bytes.TrimSpace(t.Parameters)
		if len(schema) == 0 {
			schema = []byte(`{"type":"object","properties":{}}`)
		}
		if !json.Valid(schema) {
			return built{}, fmt.Errorf("anthropic: tool %q has an invalid parameter schema", t.Name)
		}
		r.Tools = append(r.Tools, apiTool{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	r.Thinking = o.thinkingFor(model)
	if r.Thinking != nil && r.Thinking.BudgetTokens >= maxTokens {
		return built{}, fmt.Errorf("anthropic: thinking_budget (%d) must be less than max_tokens (%d)",
			r.Thinking.BudgetTokens, maxTokens)
	}
	if o.effort != "" {
		r.OutputConfig = &apiOutputConfig{Effort: o.effort}
	}
	addCacheBreakpoints(&r)

	var b built
	if r.Thinking != nil && r.Thinking.Display == "updates" {
		b.betas = append(b.betas, betaDisplayUpdates)
	}
	// Encoder instead of json.Marshal so that <, > and & in code are sent as
	// they are rather than as < escapes.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return built{}, fmt.Errorf("anthropic: encoding request: %w", err)
	}
	b.body = buf.Bytes()
	b.thinking = thinking
	return b, nil
}

// addCacheBreakpoints marks prompt-caching breakpoints (the API allows at
// most 4): the system block, the last tool, and the last block of the last
// two user messages. The breakpoint on the previous user message lands
// exactly where the previous request wrote its cache entry, so that entry is
// read back even when the newest turn added many blocks. Moving markers
// never invalidates thinking blocks.
func addCacheBreakpoints(r *apiRequest) {
	if n := len(r.System); n > 0 {
		r.System[n-1].CacheControl = &cacheControl{Type: "ephemeral"}
	}
	if n := len(r.Tools); n > 0 {
		r.Tools[n-1].CacheControl = &cacheControl{Type: "ephemeral"}
	}
	marked := 0
	for i := len(r.Messages) - 1; i >= 0 && marked < 2; i-- {
		m := &r.Messages[i]
		if m.Role != "user" || len(m.Content) == 0 {
			continue
		}
		m.Content[len(m.Content)-1].CacheControl = &cacheControl{Type: "ephemeral"}
		marked++
	}
}

// convertMessages translates the history into API messages. It drops what
// the API cannot take (empty text, foreign thinking blocks, blocks in the
// wrong role), merges consecutive messages of the same role (the API wants
// alternation), makes tool_use ids unique (see toolIDs), puts tool results
// first in each user message, and returns how many thinking blocks it kept.
func convertMessages(msgs []llm.Message, skip func(llm.Block) bool) ([]apiMessage, int) {
	var out []apiMessage
	thinking := 0
	ids := newToolIDs()
	for _, m := range msgs {
		var role string
		switch m.Role {
		case llm.RoleUser:
			role = "user"
		case llm.RoleAssistant:
			role = "assistant"
		default:
			continue // unknown role: nothing sensible to send
		}
		var content []apiBlock
		var raw []string // ToolCallID of each block of content, as stored
		for _, b := range m.Blocks {
			ab, ok := convertBlock(m.Role, b, skip)
			if !ok {
				continue
			}
			if ab.Type == "thinking" || ab.Type == "redacted_thinking" {
				thinking++
			}
			content = append(content, ab)
			raw = append(raw, b.ToolCallID)
		}
		if len(content) == 0 {
			continue
		}
		merged := len(out) > 0 && out[len(out)-1].Role == role
		ids.assign(role, merged, content, raw)
		if merged {
			n := len(out)
			out[n-1].Content = append(out[n-1].Content, content...)
			continue
		}
		out = append(out, apiMessage{Role: role, Content: content})
	}
	for i := range out {
		if out[i].Role == "user" {
			out[i].Content = resultsFirst(out[i].Content)
		}
	}
	if len(out) > 0 && out[0].Role != "user" {
		first := apiMessage{Role: "user", Content: []apiBlock{{Type: "text", Text: placeholderFirstUser}}}
		out = append([]apiMessage{first}, out...)
	}
	return out, thinking
}

// convertBlock translates one block; ok is false when it must not be sent.
func convertBlock(role llm.Role, b llm.Block, skip func(llm.Block) bool) (apiBlock, bool) {
	switch {
	case b.Type == llm.BlockText:
		// The API rejects empty and whitespace-only text blocks.
		if strings.TrimSpace(b.Text) == "" {
			return apiBlock{}, false
		}
		return apiBlock{Type: "text", Text: b.Text}, true

	case b.Type == llm.BlockToolResult && role == llm.RoleUser:
		out := apiBlock{Type: "tool_result", ToolUseID: sanitizeID(b.ToolCallID), IsError: b.IsError}
		if strings.TrimSpace(b.ToolOutput) != "" {
			out.Content = b.ToolOutput // otherwise omitted: content is optional
		}
		return out, true

	case b.Type == llm.BlockToolCall && role == llm.RoleAssistant:
		input, _ := objectJSON(b.ToolInput)
		return apiBlock{Type: "tool_use", ID: sanitizeID(b.ToolCallID), Name: b.ToolName, Input: input}, true

	case b.Type == llm.BlockThinking && role == llm.RoleAssistant:
		// Only Anthropic thinking can go back, and only with the signature
		// (or redacted data) the API gave us; anything else is dropped.
		if skip != nil && skip(b) {
			return apiBlock{}, false
		}
		if data := b.Meta[metaRedacted]; data != "" {
			return apiBlock{Type: "redacted_thinking", Data: data}, true
		}
		if sig := b.Meta[metaSignature]; sig != "" {
			text := b.Text
			return apiBlock{Type: "thinking", Thinking: &text, Signature: sig}, true
		}
	}
	return apiBlock{}, false
}

// toolIDs makes tool_use ids unique across one request. Ids are only unique
// within a message by contract, and some producers restart their numbering
// (ollama's per-response call_1, a Gemini session after resume, an
// Anthropic-compatible server that sends no ids), while the API rejects a
// request whose tool_use ids repeat. A repeated id is replaced by one
// derived from it and its occurrence, and each tool_result is given the id
// of its own tool_use: the one with the same stored id in the API assistant
// message just before it. The mapping depends only on earlier messages, so
// it is the same on every request and the prompt-cache prefix stays stable.
type toolIDs struct {
	used map[string]bool     // every tool_use id sent so far
	seen map[string]int      // how often each stored id has been remapped
	turn map[string][]string // stored id -> sent ids, current assistant turn
}

func newToolIDs() *toolIDs {
	return &toolIDs{used: map[string]bool{}, seen: map[string]int{}, turn: map[string][]string{}}
}

// assign rewrites the tool ids of content, the converted blocks of one llm
// message (raw holds their stored ToolCallIDs). merged says the message
// joins the previous API message of the same role.
func (t *toolIDs) assign(role string, merged bool, content []apiBlock, raw []string) {
	if role == "assistant" && !merged {
		t.turn = map[string][]string{} // a new API assistant turn
	}
	for i := range content {
		switch {
		case role == "assistant" && content[i].Type == "tool_use":
			id := content[i].ID // already sanitizeID(raw[i])
			for t.used[id] {
				t.seen[raw[i]]++
				id = dedupID(raw[i], t.seen[raw[i]])
			}
			t.used[id] = true
			content[i].ID = id
			t.turn[raw[i]] = append(t.turn[raw[i]], id)
		case role == "user" && content[i].Type == "tool_result":
			// Results pair with calls in order when a turn repeats an id;
			// the last call keeps any further results with that id.
			if q := t.turn[raw[i]]; len(q) > 0 {
				content[i].ToolUseID = q[0]
				if len(q) > 1 {
					t.turn[raw[i]] = q[1:]
				}
			}
		}
	}
}

// dedupID derives the replacement for the n-th repeat of a stored id. It
// matches ^[A-Za-z0-9_-]{1,64}$ like every id sent.
func dedupID(raw string, n int) string {
	sum := sha256.Sum256([]byte(raw + "\x00" + strconv.Itoa(n)))
	return "toolu_d" + hex.EncodeToString(sum[:12])
}

// resultsFirst moves tool_result blocks to the front of a user message,
// keeping the relative order of both groups (the API requires results
// first).
func resultsFirst(blocks []apiBlock) []apiBlock {
	out := make([]apiBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "tool_result" {
			out = append(out, b)
		}
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			out = append(out, b)
		}
	}
	return out
}

// objectJSON returns raw when it is a JSON object, else "{}" and false.
// Empty input counts as an empty object.
func objectJSON(raw []byte) (json.RawMessage, bool) {
	s := bytes.TrimSpace(raw)
	if len(s) == 0 {
		return json.RawMessage("{}"), true
	}
	if s[0] != '{' || !json.Valid(s) {
		return json.RawMessage("{}"), false
	}
	return json.RawMessage(s), true
}

// sanitizeID makes a tool-call id acceptable to the API
// (^[A-Za-z0-9_-]{1,64}$). Valid ids pass through unchanged; any other id
// (from another provider's history) is replaced by a hash of it, so the same
// input always gives the same output and a tool_use still pairs with its
// tool_result.
func sanitizeID(id string) string {
	if validID(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "toolu_h" + hex.EncodeToString(sum[:12])
}

func validID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// thinkingKey identifies a thinking block by a hash of its signature (or
// redacted data); "" for blocks this adapter would not send anyway.
func thinkingKey(b llm.Block) string {
	if b.Type != llm.BlockThinking {
		return ""
	}
	var v string
	switch {
	case b.Meta[metaRedacted] != "":
		v = "r:" + b.Meta[metaRedacted]
	case b.Meta[metaSignature] != "":
		v = "s:" + b.Meta[metaSignature]
	default:
		return ""
	}
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}
