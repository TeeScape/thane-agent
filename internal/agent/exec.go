package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// Texts sent back to the model in place of a tool's output.
const (
	msgCancelled = "Cancelled: the user interrupted the run before this call ran."
	msgDenied    = "The user denied this action."
)

// runTools executes the calls of one assistant message in order and returns
// one tool_result block per call, in the same order. Once ctx is cancelled
// the remaining calls are answered as cancelled without running.
func (a *Agent) runTools(ctx context.Context, calls []llm.Block, obs core.Observer) []llm.Block {
	out := make([]llm.Block, 0, len(calls))
	for _, c := range calls {
		call := tools.Call{ID: c.ToolCallID, Name: c.ToolName, Input: c.ToolInput}
		var p tools.Preview
		var r tools.Result
		if ctx.Err() != nil {
			r = tools.Result{Output: msgCancelled, IsError: true}
		} else {
			p, r = a.runOne(ctx, c, call, obs)
		}
		obs.OnToolEnd(call, p, r)
		out = append(out, llm.Block{
			Type:       llm.BlockToolResult,
			ToolCallID: c.ToolCallID,
			ToolName:   c.ToolName,
			ToolOutput: r.Output,
			IsError:    r.IsError,
		})
	}
	return out
}

// runOne validates one call, applies the permission gate, and runs it.
func (a *Agent) runOne(ctx context.Context, b llm.Block, call tools.Call, obs core.Observer) (tools.Preview, tools.Result) {
	t, ok := a.cfg.Tools.Get(call.Name)
	if !ok {
		return tools.Preview{}, tools.Errorf("Error: unknown tool %q. Available tools: %s.",
			call.Name, strings.Join(a.cfg.Tools.Names(), ", "))
	}
	if raw, bad := b.Meta["raw_arguments"]; bad {
		return tools.Preview{}, tools.Errorf("Error: the arguments for %s were not a valid JSON object: %q. "+
			"Call the tool again with a JSON object that matches its schema.", call.Name, tools.Truncate(raw, 300))
	}
	p, err := safePreview(ctx, t, call.Name, call.Input)
	if err != nil {
		return tools.Preview{}, tools.Errorf("Error: %v", err)
	}

	// The permission gate. A refusal by the mode wins over anything the user
	// allowed earlier; Sensitive calls are asked every time.
	key := p.SessionKey
	if key == "" {
		key = call.Name
	}
	feedback := ""
	switch a.mode.Requirement(p) {
	case core.NeedRefuse:
		return p, tools.Errorf("Refused: the current permission mode (%s) does not allow %s actions. "+
			"If this action is needed, tell the user so they can change the mode.", a.mode, p.Risk)
	case core.NeedApprove:
		if p.Sensitive || !a.allowed[key] {
			if a.cfg.Approver == nil {
				return p, tools.Errorf("%s (No way to ask the user for approval in this session.)", msgDenied)
			}
			ap := a.cfg.Approver.Approve(ctx, call, p)
			if ctx.Err() != nil {
				return p, tools.Result{Output: msgCancelled, IsError: true}
			}
			feedback = strings.TrimSpace(ap.Feedback)
			switch ap.Decision {
			case core.AllowOnce:
			case core.AllowSession:
				if !p.Sensitive { // never remember approvals of secrets
					a.allowed[key] = true
				}
			default: // Deny, and any unknown value (fail closed)
				msg := msgDenied
				if feedback != "" {
					msg += "\nUser feedback: " + feedback
				}
				return p, tools.Result{Output: msg, IsError: true}
			}
		}
	}

	obs.OnToolStart(call, p)
	r := safeRun(ctx, t, call.Name, call.Input)
	if ctx.Err() != nil {
		r.IsError = true
		r.Output = strings.TrimRight(r.Output, "\n")
		if r.Output != "" {
			r.Output += "\n"
		}
		r.Output += "(interrupted by the user)"
	}
	r.Output = tools.Truncate(strings.ToValidUTF8(r.Output, "�"), tools.MaxOutput)
	if r.Output == "" {
		r.Output = "(no output)"
	}
	if feedback != "" {
		r.Output += "\n\nUser note: " + feedback
	}
	return p, r
}

// safePreview calls t.Preview, turning a panic (a bug in the tool) into an
// error so one faulty tool cannot crash the session.
func safePreview(ctx context.Context, t tools.Tool, name string, in json.RawMessage) (p tools.Preview, err error) {
	defer func() {
		if v := recover(); v != nil {
			p, err = tools.Preview{}, fmt.Errorf("internal error in tool %s: %v", name, v)
		}
	}()
	return t.Preview(ctx, in)
}

// safeRun calls t.Run, turning a panic into an error result.
func safeRun(ctx context.Context, t tools.Tool, name string, in json.RawMessage) (r tools.Result) {
	defer func() {
		if v := recover(); v != nil {
			r = tools.Errorf("internal error in tool %s: %v", name, v)
		}
	}()
	return t.Run(ctx, in)
}
