// Package tools defines the tools the model may call and the workspace
// guard every file tool goes through.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Risk classifies what a call can do; the permission mode decides which
// risks need the user's approval.
type Risk int

const (
	RiskRead  Risk = iota // reads inside the workspace
	RiskWrite             // creates or changes files
	RiskExec              // runs a program
)

func (r Risk) String() string {
	switch r {
	case RiskRead:
		return "read"
	case RiskWrite:
		return "write"
	case RiskExec:
		return "exec"
	}
	return "unknown"
}

// Call is one tool invocation requested by the model.
type Call struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// Result is what goes back to the model.
type Result struct {
	Output  string
	IsError bool
}

// Errorf builds an error Result.
func Errorf(format string, a ...any) Result {
	return Result{Output: fmt.Sprintf(format, a...), IsError: true}
}

// Preview describes a call before it runs, for the approval prompt and
// the transcript. It must be computed without side effects.
type Preview struct {
	Risk Risk
	// Summary is one line, e.g. "edit internal/x.go (+3 -1)" or
	// "run: go test ./...".
	Summary string
	// Detail is optional multi-line context shown when asking: a unified
	// diff for edits, the full command for exec.
	Detail string
	// Sensitive marks calls touching secrets (.env, keys, ...). Those always
	// need approval, whatever the mode, because their content would be sent
	// to the model provider.
	Sensitive bool
	// SessionKey identifies what "allow for this session" covers, e.g.
	// "bash:go test" or "write". Empty = the tool name.
	SessionKey string
}

// Tool is one capability offered to the model.
type Tool interface {
	Spec() llm.ToolSpec
	// Preview validates input and describes the effect. An error means the
	// input is invalid; it is returned to the model as an error result and
	// the user is not asked.
	Preview(ctx context.Context, input json.RawMessage) (Preview, error)
	// Run performs the call. It must honour ctx cancellation and never
	// panic on bad input.
	Run(ctx context.Context, input json.RawMessage) Result
}

// Registry is an ordered set of tools.
type Registry struct {
	byName map[string]Tool
	order  []string
}

// NewRegistry builds a registry. Duplicate names panic (programming error).
func NewRegistry(ts ...Tool) *Registry {
	r := &Registry{byName: map[string]Tool{}}
	for _, t := range ts {
		r.Add(t)
	}
	return r
}

// Add registers t.
func (r *Registry) Add(t Tool) {
	name := t.Spec().Name
	if _, dup := r.byName[name]; dup {
		panic("tools: duplicate tool " + name)
	}
	r.byName[name] = t
	r.order = append(r.order, name)
}

// Get finds a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

// Names lists tool names in registration order.
func (r *Registry) Names() []string { return append([]string(nil), r.order...) }

// Specs lists tool specs in registration order.
func (r *Registry) Specs() []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byName[n].Spec())
	}
	return out
}

// Decode unmarshals a tool input object into v. Unknown fields are
// tolerated (models add them); a missing or non-object input is an error.
func Decode(input json.RawMessage, v any) error {
	s := strings.TrimSpace(string(input))
	if s == "" || s == "null" {
		s = "{}"
	}
	if !strings.HasPrefix(s, "{") {
		return fmt.Errorf("arguments must be a JSON object")
	}
	if err := json.Unmarshal([]byte(s), v); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}

// Truncate keeps at most max bytes of s (on a rune boundary), noting how
// much was cut. max <= 0 means no limit.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n… [truncated %d of %d bytes]", len(s)-cut, len(s))
}

// MaxOutput is the default cap on tool output returned to the model.
const MaxOutput = 30000

// Schema builds a JSON Schema object for a tool's parameters from a
// property map and the required names. Each property is itself a schema
// map (use only the portable keywords listed on llm.ToolSpec).
func Schema(props map[string]any, required ...string) json.RawMessage {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}
