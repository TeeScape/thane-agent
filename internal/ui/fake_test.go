package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

// fakeProvider is an llm.Provider that is never called to stream.
type fakeProvider struct {
	name, model string
}

func (p *fakeProvider) Name() string      { return p.name }
func (p *fakeProvider) Type() string      { return "fake" }
func (p *fakeProvider) Model() string     { return p.model }
func (p *fakeProvider) SetModel(m string) { p.model = m }
func (p *fakeProvider) Stream(context.Context, llm.Request, func(llm.Event)) (*llm.Response, error) {
	return nil, errors.New("fakeProvider: Stream not used")
}

// listingProvider also implements llm.ModelLister.
type listingProvider struct {
	fakeProvider
	models []string
	err    error
	list   func(ctx context.Context) ([]string, error) // overrides models/err
}

func (p *listingProvider) ListModels(ctx context.Context) ([]string, error) {
	if p.list != nil {
		return p.list(ctx)
	}
	return p.models, p.err
}

// fakeEngine is a scripted core.Engine.
type fakeEngine struct {
	prov     llm.Provider
	window   int
	mode     core.Mode
	history  []llm.Message
	stats    core.Stats
	inputs   []string
	run      func(ctx context.Context, input string, obs core.Observer) error
	compact  func(ctx context.Context, obs core.Observer) error
	resets   int
	compacts int
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{prov: &fakeProvider{name: "fake", model: "m1"}, mode: core.ModeAsk}
}

func (e *fakeEngine) Run(ctx context.Context, input string, obs core.Observer) error {
	e.inputs = append(e.inputs, input)
	e.history = append(e.history, llm.UserText(input))
	if e.run != nil {
		return e.run(ctx, input, obs)
	}
	return nil
}

func (e *fakeEngine) Compact(ctx context.Context, obs core.Observer) error {
	e.compacts++
	if e.compact != nil {
		return e.compact(ctx, obs)
	}
	return nil
}

func (e *fakeEngine) Reset()                            { e.resets++; e.history = nil }
func (e *fakeEngine) History() []llm.Message            { return e.history }
func (e *fakeEngine) LoadHistory(h []llm.Message)       { e.history = h }
func (e *fakeEngine) Provider() llm.Provider            { return e.prov }
func (e *fakeEngine) SetProvider(p llm.Provider, w int) { e.prov, e.window = p, w }
func (e *fakeEngine) Mode() core.Mode                   { return e.mode }
func (e *fakeEngine) SetMode(m core.Mode)               { e.mode = m }
func (e *fakeEngine) Stats() core.Stats                 { return e.stats }

// step is one scripted answer of a scriptReader.
type step struct {
	line string
	err  error
}

// scriptReader is a core.LineReader that replays steps, then io.EOF.
type scriptReader struct {
	steps   []step
	prompts []string
}

func script(lines ...string) *scriptReader {
	r := &scriptReader{}
	for _, l := range lines {
		r.steps = append(r.steps, step{line: l})
	}
	return r
}

func (r *scriptReader) then(err error) *scriptReader {
	r.steps = append(r.steps, step{err: err})
	return r
}

func (r *scriptReader) ReadLine(prompt string) (string, error) {
	r.prompts = append(r.prompts, prompt)
	if len(r.steps) == 0 {
		return "", io.EOF
	}
	s := r.steps[0]
	r.steps = r.steps[1:]
	return s.line, s.err
}

// fakeSessions is a scripted core.Sessions.
type fakeSessions struct {
	cur     string
	list    []core.SessionInfo
	hist    map[string][]llm.Message
	listErr error
	news    int
}

func (s *fakeSessions) CurrentID() string                 { return s.cur }
func (s *fakeSessions) List() ([]core.SessionInfo, error) { return s.list, s.listErr }
func (s *fakeSessions) New()                              { s.news++; s.cur = "new-session" }
func (s *fakeSessions) Resume(id string) ([]llm.Message, error) {
	h, ok := s.hist[id]
	if !ok {
		return nil, errors.New("no session " + id)
	}
	s.cur = id
	return h, nil
}

// fakeTool is a tools.Tool with a fixed spec.
type fakeTool struct{ name, desc string }

func (t fakeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: t.name, Description: t.desc, Parameters: tools.Schema(map[string]any{})}
}
func (t fakeTool) Preview(context.Context, json.RawMessage) (tools.Preview, error) {
	return tools.Preview{}, nil
}
func (t fakeTool) Run(context.Context, json.RawMessage) tools.Result { return tools.Result{} }

// noSignals is an Interrupts source that never fires.
func noSignals() (<-chan os.Signal, func()) { return nil, func() {} }

// testOptions returns Options for eng writing to out, without colour and
// without touching os/signal.
func testOptions(eng core.Engine, r core.LineReader, out *bytes.Buffer) Options {
	return Options{
		Engine:     eng,
		Reader:     r,
		In:         bytes.NewReader(nil),
		Out:        out,
		Err:        out,
		Version:    "1.0",
		Workspace:  "/work",
		Interrupts: noSignals,
	}
}

// repl runs RunREPL over the scripted lines and returns its output.
func runScript(t *testing.T, eng *fakeEngine, o func(*Options), lines ...string) string {
	t.Helper()
	var out bytes.Buffer
	opts := testOptions(eng, script(lines...), &out)
	if o != nil {
		o(&opts)
	}
	if err := RunREPL(context.Background(), opts); err != nil {
		t.Fatalf("RunREPL: %v", err)
	}
	return out.String()
}
