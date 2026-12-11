package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// clock returns a fake time source starting at t0 and advancing one minute
// per call.
func clock(t0 time.Time) func() time.Time {
	t := t0
	return func() time.Time {
		t = t.Add(time.Minute)
		return t
	}
}

var t0 = time.Date(2026, 12, 10, 15, 30, 45, 0, time.Local)

func newRec(t *testing.T, dir, ws string) *Recorder {
	t.Helper()
	r, err := NewRecorder(dir, ws, func() (string, string) { return "anthropic", "claude-opus-5-5" })
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func convo(texts ...string) []llm.Message {
	var h []llm.Message
	for i, s := range texts {
		if i%2 == 0 {
			h = append(h, llm.UserText(s))
		} else {
			h = append(h, llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: s}}})
		}
	}
	return h
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		// Lock files are expected while a session is held; lock_test.go
		// checks them.
		if strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		names = append(names, e.Name())
	}
	return names
}

var idRE = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{4}$`)

func TestNoFileBeforeFirstMessage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	r := newRec(t, dir, t.TempDir())
	if !idRE.MatchString(r.CurrentID()) {
		t.Fatalf("id %q", r.CurrentID())
	}
	if err := r.Save(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("directory created before the first message: %v", err)
	}
	if l, err := r.List(); err != nil || len(l) != 0 {
		t.Fatalf("list %v %v", l, err)
	}
	if _, ok := r.Latest(); ok {
		t.Fatal("latest without sessions")
	}
}

func TestSaveAtomicWithPrivatePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "thane", "sessions")
	ws := t.TempDir()
	r := newRec(t, dir, ws)
	r.now = clock(t0)
	h := convo("fix the   bug\nin main.go", "ok")
	h = append(h, llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{
		Type: llm.BlockToolCall, ToolCallID: "c1", ToolName: "read_file",
		ToolInput: json.RawMessage(`{"path":"main.go"}`), Meta: map[string]string{"gemini.thought_signature": "sig"},
	}}})
	if err := r.Save(h); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v %v", st.Mode().Perm(), err)
	}
	path := filepath.Join(dir, r.CurrentID()+".json")
	fst, err := os.Stat(path)
	if err != nil || fst.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v %v", fst.Mode().Perm(), err)
	}
	if names := files(t, dir); len(names) != 1 {
		t.Fatalf("leftover files: %v", names)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f sessionFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	m := f.Meta
	if m.ID != r.CurrentID() || m.Workspace != r.workspace || m.Provider != "anthropic" ||
		m.Model != "claude-opus-5-5" || m.Messages != 3 || m.Title != "fix the bug in main.go" || m.Version != 1 {
		t.Fatalf("meta %+v", m)
	}
	if len(f.Messages) != 3 || f.Messages[2].Blocks[0].Meta["gemini.thought_signature"] != "sig" {
		t.Fatalf("messages not round-tripped: %+v", f.Messages)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(data)), `{
 "meta"`) {
		t.Fatal("meta must come first in the file")
	}

	// A second save replaces the file; created and title stay.
	if err := r.Save(append(h, llm.UserText("more"))); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	var f2 sessionFile
	if err := json.Unmarshal(data, &f2); err != nil {
		t.Fatal(err)
	}
	if f2.Meta.Messages != 4 || !f2.Meta.Created.Equal(m.Created) || !f2.Meta.Updated.After(m.Updated) || f2.Meta.Title != m.Title {
		t.Fatalf("meta after second save %+v", f2.Meta)
	}
	if names := files(t, dir); len(names) != 1 {
		t.Fatalf("leftover files: %v", names)
	}
}

func TestFailedSaveKeepsOldFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "sessions")
	r := newRec(t, dir, t.TempDir())
	if err := r.Save(convo("first")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, r.CurrentID()+".json")
	before, _ := os.ReadFile(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := r.Save(convo("first", "second", "third")); err == nil {
		t.Fatal("save into a read-only directory must fail")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("failed save changed the file")
	}
}

func TestSaveTightensExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := newRec(t, dir, t.TempDir())
	if err := r.Save(convo("x")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
}

func TestListNewestFirstForThisWorkspace(t *testing.T) {
	dir := t.TempDir()
	wsA, wsB := t.TempDir(), t.TempDir()
	now := clock(t0)

	a := newRec(t, dir, wsA)
	a.now = now
	a.New()
	idOld := a.CurrentID()
	if err := a.Save(convo("old session")); err != nil {
		t.Fatal(err)
	}
	a.New()
	idNew := a.CurrentID()
	if err := a.Save(convo("new session")); err != nil {
		t.Fatal(err)
	}
	b := newRec(t, dir, wsB)
	b.now = now
	if err := b.Save(convo("other workspace")); err != nil {
		t.Fatal(err)
	}
	// Junk in the directory is ignored.
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(dir, ".save-1.tmp"), []byte("{}"), 0o600)

	l, err := a.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 2 || l[0].ID != idNew || l[1].ID != idOld {
		t.Fatalf("list %+v", l)
	}
	if l[0].Title != "new session" || l[0].Provider != "anthropic" || l[0].Model != "claude-opus-5-5" || l[0].Messages != 1 || l[0].Updated.IsZero() {
		t.Fatalf("info %+v", l[0])
	}
	if id, ok := a.Latest(); !ok || id != idNew {
		t.Fatalf("latest %q %v", id, ok)
	}

	// Updating the old session makes it the newest.
	if _, err := a.Resume(idOld); err != nil {
		t.Fatal(err)
	}
	if err := a.Save(convo("old session", "reply")); err != nil {
		t.Fatal(err)
	}
	if id, _ := a.Latest(); id != idOld {
		t.Fatalf("latest after update %q", id)
	}
	if lb, _ := b.List(); len(lb) != 1 || lb[0].Title != "other workspace" {
		t.Fatalf("workspace B list %+v", lb)
	}
}

func TestResumeByUniquePrefix(t *testing.T) {
	dir := t.TempDir()
	ws := t.TempDir()
	r := newRec(t, dir, ws)
	r.now = clock(t0)
	for _, id := range []string{"20261210-150000-aaaa", "20261210-150000-aaab", "20261210-160000-bbbb"} {
		r.id, r.title, r.created = id, "", time.Time{}
		if err := r.Save(convo("session "+id, "reply")); err != nil {
			t.Fatal(err)
		}
	}
	other := newRec(t, dir, t.TempDir())
	other.id = "20261210-170000-cccc"
	if err := other.Save(convo("elsewhere")); err != nil {
		t.Fatal(err)
	}
	r.New()

	h, err := r.Resume("20261210-16")
	if err != nil {
		t.Fatal(err)
	}
	if r.CurrentID() != "20261210-160000-bbbb" || len(h) != 2 || h[0].Text() != "session 20261210-160000-bbbb" {
		t.Fatalf("resumed %q: %+v", r.CurrentID(), h)
	}
	if _, err := r.Resume("20261210-15"); err == nil || !strings.Contains(err.Error(), "matches 2 sessions") {
		t.Fatalf("ambiguous prefix: %v", err)
	}
	if r.CurrentID() != "20261210-160000-bbbb" {
		t.Fatal("a failed resume must not change the current id")
	}
	if _, err := r.Resume("20261210-150000-aaaa"); err != nil {
		t.Fatalf("full id: %v", err)
	}
	for _, bad := range []string{"", "nope", "../x", "20261210-150000-aaaa.json", "/etc/passwd", "20261210-170000-cccc"} {
		if _, err := r.Resume(bad); err == nil {
			t.Errorf("Resume(%q) succeeded", bad)
		}
	}

	// Saving after a resume updates that session, keeping its title.
	if err := r.Save(convo("session 20261210-150000-aaaa", "reply", "Summary of the earlier conversation", "x")); err != nil {
		t.Fatal(err)
	}
	l, _ := r.List()
	if len(l) != 3 || l[0].ID != "20261210-150000-aaaa" || l[0].Messages != 4 || l[0].Title != "session 20261210-150000-aaaa" {
		t.Fatalf("list after resume+save %+v", l)
	}
	if len(files(t, dir)) != 4 {
		t.Fatalf("files %v", files(t, dir))
	}
}

func TestNewStartsFreshSession(t *testing.T) {
	dir := t.TempDir()
	r := newRec(t, dir, t.TempDir())
	r.now = clock(t0)
	if err := r.Save(convo("one")); err != nil {
		t.Fatal(err)
	}
	first := r.CurrentID()
	r.New()
	second := r.CurrentID()
	if second == first || !idRE.MatchString(second) {
		t.Fatalf("ids %q %q", first, second)
	}
	if len(files(t, dir)) != 1 {
		t.Fatal("New must not create a file")
	}
	if err := r.Save(convo("two")); err != nil {
		t.Fatal(err)
	}
	l, _ := r.List()
	if len(l) != 2 || l[0].ID != second || l[0].Title != "two" {
		t.Fatalf("list %+v", l)
	}
}

func TestWorkspaceMatchesThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	a := newRec(t, dir, real)
	if err := a.Save(convo("x")); err != nil {
		t.Fatal(err)
	}
	b := newRec(t, dir, link)
	if id, ok := b.Latest(); !ok || id != a.CurrentID() {
		t.Fatal("same workspace through a symlink not matched")
	}
}

func TestTitle(t *testing.T) {
	long := strings.Repeat("ก", 100)
	h := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolOutput: "x"}}},
		llm.UserText(long),
	}
	got := titleOf(h)
	if n := len([]rune(got)); n != 60 || !strings.HasSuffix(got, "…") {
		t.Fatalf("title %q (%d runes)", got, n)
	}
	if titleOf(nil) != "" {
		t.Fatal("empty history title")
	}
}

func TestNewRecorderErrors(t *testing.T) {
	if _, err := NewRecorder("", "/x", nil); err == nil {
		t.Fatal("empty dir accepted")
	}
	r, err := NewRecorder(t.TempDir(), t.TempDir(), nil) // nil current is allowed
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Save(convo("x")); err != nil {
		t.Fatal(err)
	}
}
