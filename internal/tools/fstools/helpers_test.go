package fstools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// env is a workspace in a temp dir with the file tools bound to it.
type env struct {
	t     *testing.T
	ws    *tools.Workspace
	root  string
	tools map[string]tools.Tool
	st    *state
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ws, err := tools.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ws: ws, root: ws.Root, tools: map[string]tools.Tool{}}
	for _, tl := range New(ws) {
		e.tools[tl.Spec().Name] = tl
	}
	e.st = e.tools["read_file"].(*readFile).s
	return e
}

// outsideDir is a real directory outside the workspace.
func outsideDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func js(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

type args = map[string]any

// put writes a file under the root, creating parent directories.
func (e *env) put(rel, content string) string {
	e.t.Helper()
	p := filepath.Join(e.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) get(rel string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.root, filepath.FromSlash(rel)))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *env) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(e.root, filepath.FromSlash(rel)))
	return err == nil
}

func (e *env) symlink(target, rel string) {
	e.t.Helper()
	p := filepath.Join(e.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		e.t.Fatal(err)
	}
}

// touchLater moves a file's mtime forward so a change is always visible.
func (e *env) touchLater(rel string) {
	e.t.Helper()
	p := filepath.Join(e.root, filepath.FromSlash(rel))
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) run(name string, a any) tools.Result {
	e.t.Helper()
	in, ok := a.(json.RawMessage)
	if !ok {
		in = js(a)
	}
	r := e.tools[name].Run(context.Background(), in)
	if strings.Contains(r.Output, "internal error") {
		e.t.Fatalf("%s panicked: %s", name, r.Output)
	}
	return r
}

func (e *env) ok(name string, a any) string {
	e.t.Helper()
	r := e.run(name, a)
	if r.IsError {
		e.t.Fatalf("%s %v: unexpected error: %s", name, a, r.Output)
	}
	return r.Output
}

// fail runs a call that must fail with an error mentioning want.
func (e *env) fail(name string, a any, want string) string {
	e.t.Helper()
	r := e.run(name, a)
	if !r.IsError {
		e.t.Fatalf("%s %v: expected error containing %q, got output:\n%s", name, a, want, r.Output)
	}
	if !strings.Contains(r.Output, want) {
		e.t.Fatalf("%s %v: error %q does not contain %q", name, a, r.Output, want)
	}
	return r.Output
}

func (e *env) preview(name string, a any) (tools.Preview, error) {
	e.t.Helper()
	in, ok := a.(json.RawMessage)
	if !ok {
		in = js(a)
	}
	return e.tools[name].Preview(context.Background(), in)
}

func (e *env) mustPreview(name string, a any) tools.Preview {
	e.t.Helper()
	p, err := e.preview(name, a)
	if err != nil {
		e.t.Fatalf("%s preview %v: %v", name, a, err)
	}
	return p
}

func contains(t *testing.T, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		t.Fatalf("output does not contain %q:\n%s", sub, s)
	}
}

func notContains(t *testing.T, s, sub string) {
	t.Helper()
	if strings.Contains(s, sub) {
		t.Fatalf("output unexpectedly contains %q:\n%s", sub, s)
	}
}
