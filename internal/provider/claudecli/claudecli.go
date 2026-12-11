// Package claudecli uses the user's logged-in Claude Code subscription by
// running the `claude` binary as a plain model: its own tools, MCP servers,
// plugins, hooks, skills and CLAUDE.md files are kept out of the call, so
// every action still goes through thane's tools and permission gate. Tool
// calls travel as text (see protocol.go).
package claudecli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// DefaultModel is empty: --model is omitted and Claude Code picks its own
// default.
const DefaultModel = ""

// Provider runs one `claude -p` process per model call.
type Provider struct {
	name   string
	bin    string // absolute path of the claude binary
	secret string // cfg.APIKey (normally empty); only used for redaction
	maxTok int

	mu    sync.Mutex
	model string
}

// New finds the claude binary: Extra["claude_bin"] (a leading "~/" is
// expanded) or "claude" on PATH.
func New(cfg llm.ProviderConfig) (llm.Provider, error) {
	bin := strings.TrimSpace(cfg.Extra["claude_bin"])
	if bin == "" {
		bin = "claude"
	} else if strings.HasPrefix(bin, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("claude-cli: %v", err)
		}
		bin = filepath.Join(home, bin[2:])
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("claude-cli: claude binary not found (%v); install Claude Code or set extra.claude_bin", err)
	}
	if path, err = filepath.Abs(path); err != nil { // claude runs in a temp dir
		return nil, fmt.Errorf("claude-cli: %v", err)
	}
	if err := checkModel(cfg.Model); err != nil {
		return nil, err
	}
	return &Provider{name: cfg.Name, bin: path, secret: cfg.APIKey, maxTok: cfg.MaxTokens, model: cfg.Model}, nil
}

func (p *Provider) Name() string { return p.name }
func (p *Provider) Type() string { return "claude-cli" }

func (p *Provider) Model() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model
}

func (p *Provider) SetModel(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.model = model
}

// ListModels returns Claude Code's model aliases.
func (p *Provider) ListModels(ctx context.Context) ([]string, error) {
	return []string{"opus", "sonnet", "haiku"}, nil
}

// modelRE allows aliases ("opus"), full ids ("claude-opus-4-7[1m]") and
// cloud ids ("us.anthropic.claude-...:0"). It also keeps the value from
// looking like a command-line flag.
var modelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,199}$`)

func checkModel(m string) error {
	if m != "" && !modelRE.MatchString(m) {
		return fmt.Errorf("claude-cli: invalid model name %q", m)
	}
	return nil
}

// args is the claude command line. The isolation flags were checked against
// Claude Code 2.1.143 (system/init event, --debug-file log, CLI source):
//   - --tools "": no built-in tools, so claude itself can do nothing;
//   - --strict-mcp-config (and no --mcp-config): no MCP servers;
//   - --setting-sources "": no user/project/local settings, which means no
//     hooks, no plugins, no user skills and no CLAUDE.md files;
//   - --disable-slash-commands: no skills or slash commands;
//   - --no-session-persistence: no transcript written under ~/.claude.
//
// Values are attached with "=" so that text starting with "-" can never be
// read as another flag, and pass through argSafe.
func args(system, model string) []string {
	a := []string{
		"-p",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--tools", "",
		"--no-session-persistence",
		"--strict-mcp-config",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--system-prompt=" + argSafe(system),
	}
	if model != "" {
		a = append(a, "--model="+argSafe(model))
	}
	return a
}

// argSafe replaces NUL bytes with U+FFFD. exec refuses an argument that
// holds a NUL, so one NUL in the system prompt (it carries the project's
// AGENTS.md, which a cloned repo controls) would make every call fail
// before claude starts.
func argSafe(s string) string {
	return strings.ReplaceAll(s, "\x00", "\uFFFD")
}

// childEnv is the user's environment with these changes:
//   - ANTHROPIC_API_KEY is removed: with it set, `claude -p` bills that API
//     key instead of the logged-in subscription this provider is for;
//   - CLAUDE_CODE_DISABLE_CLAUDE_MDS / _AUTO_MEMORY: no CLAUDE.md or
//     MEMORY.md (a second guard besides --setting-sources);
//   - CLAUDE_CODE_DISABLE_ATTACHMENTS: claude would otherwise read any file
//     named as "@path" in the prompt text (which holds tool output), outside
//     thane's permission gate;
//   - ENABLE_CLAUDEAI_MCP_SERVERS=false: no claude.ai connectors;
//   - CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: no telemetry, error
//     reporting or update checks;
//   - CLAUDE_CODE_MAX_OUTPUT_TOKENS when a limit is set.
func childEnv(base []string, maxTokens int) []string {
	set := map[string]string{
		"CLAUDE_CODE_DISABLE_CLAUDE_MDS":           "1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "1",
		"CLAUDE_CODE_DISABLE_ATTACHMENTS":          "1",
		"ENABLE_CLAUDEAI_MCP_SERVERS":              "false",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
	}
	if maxTokens > 0 {
		set["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = strconv.Itoa(maxTokens)
	}
	out := make([]string, 0, len(base)+len(set))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, replaced := set[k]; replaced || k == "ANTHROPIC_API_KEY" {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+set[k])
	}
	return out
}

// Stream runs claude once. The conversation goes in on stdin; stream-json
// events come back on stdout, one JSON object per line.
func (p *Provider) Stream(ctx context.Context, req llm.Request, onEvent func(llm.Event)) (*llm.Response, error) {
	if onEvent == nil {
		onEvent = func(llm.Event) {}
	}
	model := p.Model()
	if err := checkModel(model); err != nil {
		return nil, err
	}
	prompt := serializeHistory(req.Messages)
	if prompt == "" {
		return nil, errors.New("claude-cli: empty conversation")
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = p.maxTok
	}

	// claude runs in a fresh empty directory, so nothing from the user's
	// projects (CLAUDE.md, .claude/, .mcp.json) is near it.
	dir, err := os.MkdirTemp("", "thane-claude-")
	if err != nil {
		return nil, fmt.Errorf("claude-cli: %v", err)
	}
	defer os.RemoveAll(dir)

	// rctx also ends when thane aborts the run itself (failed isolation check).
	rctx, abort := context.WithCancel(ctx)
	defer abort()
	cmd := exec.CommandContext(rctx, p.bin, args(buildSystemPrompt(req.System, req.Tools), model)...)
	cmd.Dir = dir
	cmd.Env = childEnv(os.Environ(), maxTok)
	cmd.Stdin = strings.NewReader(prompt)
	stderr := &tailBuffer{max: 4 << 10}
	cmd.Stderr = stderr
	setProcessGroup(cmd) // cancelling rctx kills claude and all its children
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("claude-cli: %v", err)
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("claude-cli: starting claude: %v", err)
	}
	// Closing our end of the pipe unblocks the reader at once on cancel,
	// even if some process still holds the write end.
	stop := context.AfterFunc(rctx, func() { stdout.Close() })
	defer stop()

	r := newRun(onEvent, len(req.Tools) > 0)
	readErr := llm.ReadNDJSON(stdout, r.handle)
	if readErr != nil {
		// Reading stopped early (cancel, failed check, oversized line):
		// stop claude too, or it could block forever writing to the pipe.
		abort()
	}
	waitErr := cmd.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.abortErr != nil {
		return nil, r.abortErr
	}
	tail := stderr.String()
	if readErr != nil {
		return nil, p.fail("reading claude output: "+readErr.Error(), tail)
	}
	if said, ok := r.loginProblem(); ok {
		return nil, p.notLoggedIn(said, tail)
	}
	if r.result == nil {
		if waitErr != nil {
			return nil, p.fail("claude failed: "+waitErr.Error(), tail)
		}
		return nil, p.fail("stream ended unexpectedly", tail)
	}
	if r.result.IsError {
		return nil, p.resultError(r.result, tail)
	}
	if waitErr != nil {
		return nil, p.fail("claude failed: "+waitErr.Error(), tail)
	}
	return r.finish(), nil
}

// fail builds an error from msg and the end of claude's stderr, with
// anything that looks like a credential removed.
func (p *Provider) fail(msg, stderrTail string) error {
	return &llm.APIError{Provider: p.name, Message: p.redact(withTail(msg, stderrTail))}
}

func (p *Provider) resultError(res *cliEvent, stderrTail string) error {
	msg := strings.TrimSpace(res.Result)
	if msg == "" {
		var errs []string
		for _, e := range res.Errors {
			var s string
			if json.Unmarshal(e, &s) != nil {
				s = string(e)
			}
			errs = append(errs, s)
		}
		msg = strings.Join(errs, "; ")
	}
	if msg == "" {
		msg = "claude reported an error (" + res.Subtype + ")"
	}
	status := 0
	if res.APIErrorStatus != nil {
		status = *res.APIErrorStatus
	}
	return &llm.APIError{Provider: p.name, Status: status, Message: p.redact(withTail(msg, stderrTail)),
		Retryable: llm.IsRetryableStatus(status)}
}

// loginProblem reports whether claude failed because it is not logged in
// (or its login expired), and what claude said about it.
func (r *run) loginProblem() (said string, ok bool) {
	if r.result != nil {
		said = strings.TrimSpace(r.result.Result)
	}
	if r.authFailed {
		if said == "" {
			said = strings.TrimSpace(r.text.String()) // claude's synthetic message
		}
		return said, true
	}
	if r.result != nil && r.result.IsError &&
		(strings.HasPrefix(said, "Not logged in") || strings.Contains(said, "/login")) {
		return said, true
	}
	return "", false
}

// notLoggedIn replaces claude's advice ("Please run /login") with advice
// that works from thane: /login is a command of claude's own REPL, and thane
// has none.
func (p *Provider) notLoggedIn(said, stderrTail string) error {
	msg := "Claude Code is not logged in"
	if said != "" {
		msg += " (claude said: " + said + ")"
	}
	msg += ". Run `claude` in a terminal and type /login there (or run `claude auth login`), then try again; or switch to another provider with /provider."
	return &llm.APIError{Provider: p.name, Message: p.redact(withTail(msg, stderrTail))}
}

func withTail(msg, tail string) string {
	if tail = strings.TrimSpace(tail); tail != "" {
		msg += "\nclaude stderr: " + tail
	}
	return msg
}

// tokenRE matches credentials that could show up in claude's messages.
var tokenRE = regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{8,}|(?i:bearer)\s+[A-Za-z0-9._~+/=-]{8,}`)

func (p *Provider) redact(s string) string {
	s = llm.Redact(s, p.secret, os.Getenv("ANTHROPIC_API_KEY"), os.Getenv("ANTHROPIC_AUTH_TOKEN"),
		os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
	return tokenRE.ReplaceAllString(s, "[REDACTED]")
}

// cliEvent is one stream-json line. Only the fields thane uses are decoded.
type cliEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`

	// system/init. The lists are pointers: a list that is missing or null
	// (nil) must not pass for an empty one (see checkInit).
	Model      string             `json:"model"`
	Tools      *[]json.RawMessage `json:"tools"`
	MCPServers *[]json.RawMessage `json:"mcp_servers"`
	Plugins    *[]json.RawMessage `json:"plugins"`

	// assistant: claude's own error code on a synthetic message, for
	// example "authentication_failed". Kept raw: other events use the same
	// key, and a shape change there must not make the whole line unreadable.
	Error json.RawMessage `json:"error"`

	// system/api_retry
	Attempt      int  `json:"attempt"`
	MaxRetries   int  `json:"max_retries"`
	RetryDelayMS int  `json:"retry_delay_ms"`
	ErrorStatus  *int `json:"error_status"`

	// stream_event: a raw Anthropic Messages streaming event
	Event *struct {
		Type  string `json:"type"`
		Delta struct {
			Type       string `json:"type"`
			Text       string `json:"text"`
			Thinking   string `json:"thinking"`
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	} `json:"event"`

	// assistant: one complete message (or content block)
	Message *struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content"`
	} `json:"message"`

	// result
	IsError        bool              `json:"is_error"`
	Result         string            `json:"result"`
	Errors         []json.RawMessage `json:"errors"` // strings, but kept raw so a change cannot hide the result
	StopReason     string            `json:"stop_reason"`
	APIErrorStatus *int              `json:"api_error_status"`
	TotalCostUSD   *float64          `json:"total_cost_usd"`
	Usage          *struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// run collects the events of one claude process.
type run struct {
	onEvent func(llm.Event)
	tools   bool    // tools were offered: parse tool calls
	filter  *filter // hides tool-call markup from streamed text
	ids     func(n int) string
	nCalls  int

	sawInit   bool
	model     string
	streamed  strings.Builder // text from stream_event deltas
	text      strings.Builder // text from assistant messages (authoritative)
	sawText   bool
	thinking  []string
	stop      string // stop_reason from message_delta
	result    *cliEvent
	abortErr  error
	sentDelta bool

	authFailed bool // an assistant event carried error "authentication_failed"
}

func newRun(onEvent func(llm.Event), tools bool) *run {
	r := &run{onEvent: onEvent, tools: tools}
	// Call ids get a random part so they stay unique across the session
	// (thane may later send this history to a provider that requires it).
	var b [4]byte
	_, _ = rand.Read(b[:])
	prefix := hex.EncodeToString(b[:])
	r.ids = func(n int) string { return fmt.Sprintf("call_%s_%d", prefix, n) }
	r.filter = &filter{
		text: func(s string) {
			if s != "" {
				r.onEvent(llm.Event{Type: llm.EventTextDelta, Text: s})
			}
		},
		call: func(c parsedCall) {
			r.nCalls++
			r.onEvent(llm.Event{Type: llm.EventToolCallStart, ToolName: c.Name, ToolCallID: r.ids(r.nCalls)})
		},
	}
	return r
}

// handle processes one stdout line. Lines that are not JSON objects are
// ignored. A non-nil error stops reading.
func (r *run) handle(line []byte) error {
	var ev cliEvent
	if json.Unmarshal(line, &ev) != nil {
		return nil
	}
	if ev.Type == "system" && ev.Subtype == "init" {
		return r.checkInit(&ev)
	}
	if !r.sawInit && (ev.Type == "stream_event" || ev.Type == "assistant" || ev.Type == "result") {
		r.abortErr = errors.New("claude-cli: claude did not report its setup (no system/init event); refusing to use it")
		return r.abortErr
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "api_retry" {
			r.onEvent(llm.Event{Type: llm.EventInfo, Text: retryText(&ev)})
		}
	case "stream_event":
		if ev.Event == nil || ev.Event.Type == "" {
			return nil
		}
		d := ev.Event.Delta
		switch {
		case ev.Event.Type == "content_block_delta" && d.Type == "text_delta":
			r.textDelta(d.Text)
		case ev.Event.Type == "content_block_delta" && d.Type == "thinking_delta" && d.Thinking != "":
			r.onEvent(llm.Event{Type: llm.EventThinkingDelta, Text: d.Thinking})
		case ev.Event.Type == "message_delta" && d.StopReason != "":
			r.stop = d.StopReason
		}
	case "assistant":
		var code string
		if json.Unmarshal(ev.Error, &code) == nil && code == "authentication_failed" {
			r.authFailed = true
		}
		if ev.Message == nil {
			return nil
		}
		for _, c := range ev.Message.Content {
			switch c.Type {
			case "text":
				r.text.WriteString(c.Text)
				r.sawText = true
			case "thinking":
				if strings.TrimSpace(c.Thinking) != "" {
					r.thinking = append(r.thinking, c.Thinking)
				}
			}
		}
	case "result":
		r.result = &ev
	}
	return nil
}

// checkInit verifies that claude really runs as a plain model. If it
// reports any tool, MCP server or plugin (a future version, or managed
// settings that force them), the call is stopped before the model runs:
// those could act outside thane's permission gate. Each of the three lists
// must be present: a missing or null one proves nothing (a future version
// could rename the field while still loading tools), so it fails closed.
func (r *run) checkInit(ev *cliEvent) error {
	r.sawInit = true
	r.model = ev.Model
	var missing []string
	for _, l := range []struct {
		key  string
		list *[]json.RawMessage
	}{{"tools", ev.Tools}, {"mcp_servers", ev.MCPServers}, {"plugins", ev.Plugins}} {
		if l.list == nil {
			missing = append(missing, strconv.Quote(l.key))
		}
	}
	if len(missing) > 0 {
		r.abortErr = fmt.Errorf("claude-cli: refusing to run: claude's system/init event has no %s list (missing or null), so thane cannot confirm that claude runs as a plain model without its own tools; this Claude Code version may report its setup differently",
			strings.Join(missing, ", "))
		return r.abortErr
	}
	if len(*ev.Tools)+len(*ev.MCPServers)+len(*ev.Plugins) == 0 {
		return nil
	}
	r.abortErr = fmt.Errorf("claude-cli: refusing to run: claude reported its own tools %v, MCP servers %v, plugins %v; thane needs it as a plain model",
		names(*ev.Tools), names(*ev.MCPServers), names(*ev.Plugins))
	return r.abortErr
}

// names lists strings or objects with a "name" field.
func names(items []json.RawMessage) []string {
	var out []string
	for _, it := range items {
		var s string
		var o struct {
			Name string `json:"name"`
		}
		switch {
		case json.Unmarshal(it, &s) == nil:
			out = append(out, s)
		case json.Unmarshal(it, &o) == nil && o.Name != "":
			out = append(out, o.Name)
		default:
			out = append(out, "?")
		}
	}
	return out
}

func retryText(ev *cliEvent) string {
	wait := (time.Duration(ev.RetryDelayMS) * time.Millisecond).Round(time.Second)
	if ev.ErrorStatus != nil {
		return fmt.Sprintf("retrying in %s (HTTP %d)", wait, *ev.ErrorStatus)
	}
	return fmt.Sprintf("retrying in %s (attempt %d/%d)", wait, ev.Attempt, ev.MaxRetries)
}

func (r *run) textDelta(s string) {
	if s == "" {
		return
	}
	r.streamed.WriteString(s)
	r.sentDelta = true
	if r.tools {
		r.filter.write(s)
	} else {
		r.onEvent(llm.Event{Type: llm.EventTextDelta, Text: s})
	}
}

// finish assembles the response after a successful run. The text of the
// assistant messages is authoritative; streamed deltas are for display and
// stand in (then the result's text) only if no assistant text arrived.
func (r *run) finish() *llm.Response {
	text := r.text.String()
	if !r.sawText {
		text = r.streamed.String()
		if text == "" {
			text = r.result.Result
		}
	}
	if !r.sentDelta { // nothing was streamed: show the reply now
		r.textDelta(text)
	}
	if r.tools {
		r.filter.flush()
	}

	var blocks []llm.Block
	for _, t := range r.thinking {
		blocks = append(blocks, llm.Block{Type: llm.BlockThinking, Text: t})
	}
	cut := false
	if r.tools {
		var parsed []llm.Block
		parsed, cut = parseReply(text, r.ids)
		blocks = append(blocks, parsed...)
	} else if strings.TrimSpace(text) != "" {
		blocks = append(blocks, llm.Block{Type: llm.BlockText, Text: text})
	}
	if cut {
		r.onEvent(llm.Event{Type: llm.EventInfo, Text: "claude-cli: dropped the rest of the reply where the model began writing a tool result itself"})
	}

	resp := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Blocks: blocks}}
	stop := r.result.StopReason
	if stop == "" {
		stop = r.stop
	}
	switch stop {
	case "", "end_turn", "stop_sequence":
		resp.StopReason = llm.StopEndTurn
	case "max_tokens":
		resp.StopReason = llm.StopMaxTokens
	default:
		resp.StopReason = llm.StopOther
	}
	if len(resp.Message.ToolCalls()) > 0 {
		resp.StopReason = llm.StopToolUse
	}
	if u := r.result.Usage; u != nil {
		// InputTokens is the whole prompt (context size), cached parts
		// included; the cache fields say how much of it was cached.
		resp.Usage = llm.Usage{
			InputTokens:      u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CacheReadInputTokens,
			CacheWriteTokens: u.CacheCreationInputTokens,
		}
	}
	if c := r.result.TotalCostUSD; c != nil {
		model := r.model
		if model == "" {
			model = "claude"
		}
		r.onEvent(llm.Event{Type: llm.EventInfo, Text: fmt.Sprintf("%s: API-equivalent cost $%.4f", model, *c)})
	}
	return resp
}

// tailBuffer keeps the last max bytes written to it (claude's stderr).
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// String returns the kept text as valid UTF-8 without control characters
// other than newline and tab (so it is safe to print on a terminal).
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.ToValidUTF8(string(t.buf), "") // the cut may split a character
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0)) {
			return r
		}
		return -1
	}, s)
}
