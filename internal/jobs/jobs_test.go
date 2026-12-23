package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/config"
)

func TestTemplateParses(t *testing.T) {
	f, err := Parse([]byte(Template), "template")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, j := range f.Jobs {
		kinds[j.Kind] = true
		if !j.Disabled {
			t.Errorf("template job %q is enabled; every example must start disabled", j.Name)
		}
	}
	for _, k := range Kinds {
		if !kinds[k] {
			t.Errorf("template has no %s example", k)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"no report dir":    `{"provider":"o","jobs":[]}`,
		"unknown field":    `{"report_dir":"/r","provider":"o","bogus":1}`,
		"bad kind":         `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"fix","command":"x","dir":"/"}]}`,
		"no input":         `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"summarize","dir":"/"}]}`,
		"both inputs":      `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"summarize","dir":"/","command":"x","files":["*"]}]}`,
		"dup name":         `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"summarize","dir":"/","command":"x"},{"name":"a","kind":"summarize","dir":"/","command":"x"}]}`,
		"bad name":         `{"report_dir":"/r","provider":"o","jobs":[{"name":"../x","kind":"summarize","dir":"/","command":"x"}]}`,
		"escalate review":  `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"review","dir":"/","files":["*"],"escalate_provider":"g"}]}`,
		"private no task":  `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"private","dir":"/","command":"x"}]}`,
		"per_file command": `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"review","dir":"/","command":"x"}]}`,
		"abs pattern":      `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"draft","dir":"/","files":["/etc/*"]}]}`,
		"no provider":      `{"report_dir":"/r","jobs":[{"name":"a","kind":"summarize","dir":"/","command":"x"}]}`,
		"relative dir":     `{"report_dir":"/r","provider":"o","jobs":[{"name":"a","kind":"summarize","dir":"src","command":"x"}]}`,
	}
	for name, src := range cases {
		if _, err := Parse([]byte(src), "t"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestParseDefaults(t *testing.T) {
	f, err := Parse([]byte(`{"report_dir":"/r","provider":"ollama","model":"m","language":"Thai",
		"jobs":[{"name":"a","kind":"review","dir":"/src","files":["*.go"]},
		        {"name":"b","kind":"summarize","dir":"/","command":"x","provider":"gemini"}]}`), "t")
	if err != nil {
		t.Fatal(err)
	}
	a, b := f.Jobs[0], f.Jobs[1]
	if a.Provider != "ollama" || a.Model != "m" || a.Language != "Thai" || !a.perFile() {
		t.Errorf("job a defaults: %+v", a)
	}
	if b.Provider != "gemini" || b.Model != "" || b.perFile() {
		t.Errorf("job b must not inherit the file's model for another provider: %+v", b)
	}
	if f.KeepDays != DefaultKeepDays {
		t.Errorf("keep_days = %d", f.KeepDays)
	}
}

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pat, name string
		want      bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "cmd/main.go", false},
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"cmd/**/*.go", "cmd/thane/main.go", true},
		{"cmd/**/*.go", "cmd/main.go", true},
		{"cmd/**/*.go", "internal/x.go", false},
		{"docs/**", "docs/a/b.md", true},
		{"a/*/c", "a/b/c", true},
		{"a/*/c", "a/b/x/c", false},
	}
	for _, c := range cases {
		if got := globMatch(c.pat, c.name); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v", c.pat, c.name, got)
		}
	}
}

func TestMatchFilesSkips(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "package a")
	write(t, dir, "sub/b.go", "package b")
	write(t, dir, ".git/c.go", "x")
	write(t, dir, "node_modules/d.go", "x")
	write(t, dir, ".hidden/e.go", "x")
	write(t, dir, "f.txt", "x")
	got, err := matchFiles(dir, []string{"**/*.go"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a.go,sub/b.go" {
		t.Errorf("got %v", got)
	}
}

func TestFitAndSplit(t *testing.T) {
	s := strings.Repeat("line of text\n", 1000)
	out, cut := fit(s, 1000)
	if !cut || len(out) > 1000 || !strings.Contains(out, "left out") {
		t.Errorf("fit: cut=%v len=%d", cut, len(out))
	}
	if !strings.HasPrefix(out, "line of text\n") || !strings.HasSuffix(out, "line of text\n") {
		t.Errorf("fit must keep whole lines at both ends")
	}
	if o, c := fit("short", 1000); c || o != "short" {
		t.Errorf("fit short: %q %v", o, c)
	}
	parts := split(s, 1000)
	if strings.Join(parts, "") != s {
		t.Errorf("split lost text")
	}
	for _, p := range parts {
		if len(p) > 1000 || !strings.HasSuffix(p, "\n") {
			t.Errorf("split part of %d bytes, ends %q", len(p), p[len(p)-1:])
		}
	}
	thai := strings.Repeat("ทดสอบ", 400) // no newlines, 3-byte runes
	for _, p := range split(thai, 100) {
		if !strings.ContainsRune(p, 'ท') && !strings.ContainsRune(p, 'ส') {
			continue
		}
		if strings.ToValidUTF8(p, "") != p {
			t.Fatalf("split cut a rune in half")
		}
	}
}

func TestParseVerdict(t *testing.T) {
	cases := map[string]string{
		"looks fine\nVERDICT: OK":                VerdictOK,
		"bad\nVERDICT: ESCALATE":                 VerdictEscalate,
		"**Verdict:** escalate":                  VerdictEscalate,
		"VERDICT: ESCALATE":                      VerdictEscalate, // escalate needs no reason
		"x\nVERDICT: OK\n...\nVERDICT: ESCALATE": VerdictEscalate,
		"I think this is OK.":                    VerdictUnclear,
		"checked the loop\n- verdict: ok":        VerdictOK,
		"เช็กแล้ว\nverdict： ok":                  VerdictOK,
		// OK without any reason is unclear.
		"VERDICT: OK":                                VerdictUnclear,
		"REASONS:\nVERDICT: OK":                      VerdictUnclear,
		"**Reasons:**\n-\n\nVERDICT: OK":             VerdictUnclear,
		"REASONS:\n- only docs changed\nVERDICT: OK": VerdictOK,
	}
	for in, want := range cases {
		if got := parseVerdict(in); got != want {
			t.Errorf("parseVerdict(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestCheckCitations(t *testing.T) {
	material := "นัดหมอฟัน 15 ม.ค. 2027 เวลา 10:00\nจ่ายค่าเช่า 8,500 บาท ภายใน 5 ม.ค.\nซื้อของขวัญแม่ งบ 2,000 บาท\n"
	answer := strings.Join([]string{
		"Items:",
		"- 15 ม.ค. 2027 นัดหมอฟัน [source: นัดหมอฟัน 15 ม.ค. 2027]",                // good
		"- 15 ม.ค. 8,500 บาท [source: นัดหมอฟัน 15 ม.ค. 2027 เวลา 10:00]",          // amount from another line
		"- 5 ม.ค. ค่าเช่า 8500 บาท [source: จ่ายค่าเช่า   8,500 บาท ภายใน 5 ม.ค.]", // spacing and 8500 vs 8,500 are fine
		"- ค่าน้ำ 300 บาท [source: ค่าน้ำ 300 บาท]",                                // invented
		"- ของขวัญแม่ 2,000 บาท",                                                   // no source
		"1. ของขวัญ [source: \"ซื้อของขวัญ...2,000 บาท\"]",                         // shortened with ..., list number ignored
		"",
		"| date | amount |",
		"|---|---|",
		"| 5 ม.ค. | 8,500 [source: ภายใน 5 ม.ค.] |", // 8,500 is not in its citation
		"| 15 ม.ค. | - [source: 15 ม.ค. 2027] |",
	}, "\n")
	out, res := checkCitations(answer, material)
	want := citeResult{Checked: 7, NotFound: 1, BadNumbers: 2, Uncited: 2, ItemsChecked: 9}
	if res != want {
		t.Errorf("got %+v, want %+v\n%s", res, want, out)
	}
	lines := strings.Split(out, "\n")
	checks := map[int]string{
		1: "", 2: "8,500 not in its source", 3: "", 4: "NOT FOUND", 5: "no source", 6: "", 10: "8,500 not in its source", 11: "",
	}
	for i, mark := range checks {
		has := strings.Contains(lines[i], "check this")
		if mark == "" && has {
			t.Errorf("line %d marked: %s", i, lines[i])
		}
		if mark != "" && !strings.Contains(lines[i], mark) {
			t.Errorf("line %d lacks %q: %s", i, mark, lines[i])
		}
	}
	if strings.Contains(lines[8], "check this") {
		t.Errorf("table header marked: %s", lines[8])
	}
}

func TestCheckCitationsBare(t *testing.T) {
	material := "rent 8,500 due 5 Jan\nmom gift 2,000\n"
	out, res := checkCitations("[source: rent 8,500 due 5 Jan]\n- [source:mom gift 2,000]\n2. [source: mom gift]", material)
	if res.Bare != 3 || res.ItemsChecked != 3 || res.problems() != 3 {
		t.Errorf("%+v\n%s", res, out)
	}
	if strings.Count(out, "source with no item") != 3 {
		t.Errorf("not marked:\n%s", out)
	}
}

func TestRunPrivateCitesAndChecks(t *testing.T) {
	src := t.TempDir()
	write(t, src, "notes.txt", "rent 8,500 due 5 Jan\n")
	ask := &fakeAsker{answer: func(r Request) (string, error) {
		return "- rent 9,000 [source: rent 8,500 due 5 Jan]", nil
	}}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
		"jobs":[{"name":"p","kind":"private","dir":"`+src+`","files":["*.txt"],"per_file":false,"prompt":"list amounts"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if !strings.Contains(ask.reqs[0].Prompt, "[source: the exact text]") {
		t.Errorf("private prompt does not ask for sources")
	}
	rep := read(t, res[0].Report)
	if res[0].Status != StatusCheck || !strings.Contains(rep, "9,000 not in its source") || !strings.Contains(rep, "- sources: 1 item(s)") {
		t.Errorf("%+v\n%s", res[0], rep)
	}
}

func TestCiteNoneNeedsACheck(t *testing.T) {
	src := t.TempDir()
	write(t, src, "a.txt", "rent 8,500 due 5 Jan\n")
	write(t, src, "b.txt", "nothing here\n")
	run := func(kind string, answer func(Request) (string, error)) Result {
		r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
			"jobs":[{"name":"p","kind":"`+kind+`","dir":"`+src+`","files":["*.txt"],"per_file":true,"cite":true,"prompt":"list amounts"}]}`,
			&fakeAsker{answer: answer})
		res, err := r.Run(context.Background(), f.Jobs)
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	none := func(Request) (string, error) { return "NONE", nil }
	if res := run("private", none); res.Status != StatusCheck || !strings.Contains(res.Detail, "reported nothing") {
		t.Errorf("private, all NONE: %+v", res)
	}
	if res := run("review", none); res.Status != StatusOK {
		t.Errorf("review, all NONE: %+v", res)
	}
	// One file with nothing in it is normal when another had items.
	if res := run("private", func(r Request) (string, error) {
		if strings.Contains(r.Prompt, "rent 8,500") {
			return "- rent 8,500 [source: rent 8,500 due 5 Jan]", nil
		}
		return "NONE", nil
	}); res.Status != StatusOK {
		t.Errorf("private, one NONE: %+v", res)
	}
}

func TestCiteOffByDefaultForReview(t *testing.T) {
	src := t.TempDir()
	write(t, src, "a.go", "package a")
	ask := &fakeAsker{answer: func(r Request) (string, error) { return "- a finding", nil }}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
		"jobs":[{"name":"r","kind":"review","dir":"`+src+`","files":["*.go"]}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if strings.Contains(ask.reqs[0].Prompt, "[source:") || res[0].Status != StatusOK {
		t.Errorf("review asked for sources or was marked: %+v", res[0])
	}
}

func TestCheckLocal(t *testing.T) {
	ok := []config.ProviderEntry{
		{Type: config.TypeOllama},
		{Type: config.TypeOllama, BaseURL: "http://localhost:11434"},
		{Type: config.TypeOllama, BaseURL: "http://[::1]:11434"},
		{Type: config.TypeOpenAI, BaseURL: "http://127.0.0.1:8080/v1"},
		{Type: config.TypeOllama, BaseURL: "http://pi5.lan:11434"}, // listed below
	}
	for _, e := range ok {
		if err := CheckLocal("p", e, []string{"PI5.lan"}); err != nil {
			t.Errorf("%+v: %v", e, err)
		}
	}
	bad := []config.ProviderEntry{
		{Type: config.TypeOpenAI},
		{Type: config.TypeAnthropic},
		{Type: config.TypeGemini},
		{Type: config.TypeClaudeCLI},
		{Type: config.TypeOllama, BaseURL: "http://203.0.113.5:11434"},
		{Type: config.TypeOllama, BaseURL: "https://ollama.example.com"},
	}
	for _, e := range bad {
		if err := CheckLocal("p", e, nil); err == nil {
			t.Errorf("%+v: accepted as local", e)
		}
	}
}

func TestStatePick(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	old := now.Add(-100 * time.Hour)
	st := &state{Files: map[string]look{}}
	st.mark("seen.go", old, now.Add(-time.Hour))
	st.mark("changed.go", old, now.Add(-time.Hour))
	st.mark("stale.go", old, now.Add(-50*24*time.Hour))
	st.mark("gone.go", old, now)
	files := []candidate{
		{"changed.go", old.Add(time.Second)},
		{"new.go", old},
		{"seen.go", old},
		{"stale.go", old},
	}
	got := st.pick(files, 10, now, 0)
	if strings.Join(got, ",") != "changed.go,new.go" {
		t.Errorf("pick without revisit = %v", got)
	}
	if _, ok := st.Files["gone.go"]; ok {
		t.Errorf("a deleted file stays in the state")
	}
	got = st.pick(files, 10, now, 30*24*time.Hour)
	if strings.Join(got, ",") != "changed.go,new.go,stale.go" {
		t.Errorf("pick with revisit = %v", got)
	}
	if got := st.pick(files, 1, now, 0); len(got) != 1 {
		t.Errorf("max not applied: %v", got)
	}
}

func TestPrune(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"2026-11-01", "2026-12-01", "2026-12-12", "notes", "2026-13-01", "2026-10-01"} {
		os.MkdirAll(filepath.Join(dir, d), 0o700)
		if d != "2026-10-01" { // 2026-10-01 is someone else's folder
			os.WriteFile(filepath.Join(dir, d, dayMarker), []byte(markerText), 0o600)
		}
	}
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.Local)
	removed, err := prune(dir, 30, now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(removed, ",") != "2026-11-01" {
		t.Errorf("removed %v", removed)
	}
	for _, d := range []string{"2026-12-01", "2026-12-12", "notes", "2026-13-01", "2026-10-01"} {
		if _, err := os.Stat(filepath.Join(dir, d)); err != nil {
			t.Errorf("%s removed", d)
		}
	}
}

// fakeAsker records requests and answers from a function.
type fakeAsker struct {
	mu     sync.Mutex
	reqs   []Request
	answer func(Request) (string, error)
}

func (f *fakeAsker) ask(_ context.Context, r Request) (string, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	return f.answer(r)
}

func newRunner(t *testing.T, src string, ask *fakeAsker) (*Runner, *File) {
	t.Helper()
	f, err := Parse([]byte(src), "t")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.Local)
	return &Runner{
		File: f,
		Providers: map[string]config.ProviderEntry{
			"ollama": {Type: config.TypeOllama},
			"gemini": {Type: config.TypeGemini},
		},
		Ask: ask.ask,
		Now: func() time.Time { return now },
	}, f
}

func TestRunSummarizeCommand(t *testing.T) {
	rd, src := t.TempDir(), t.TempDir()
	ask := &fakeAsker{answer: func(Request) (string, error) { return "all quiet", nil }}
	r, f := newRunner(t, `{"report_dir":"`+rd+`","provider":"ollama","model":"qwen","language":"Thai",
		"jobs":[{"name":"log","kind":"summarize","dir":"`+src+`","command":"echo disk almost full"}]}`, ask)
	res, err := r.Run(context.Background(), f.Jobs)
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Status != StatusOK {
		t.Fatalf("status %s: %s", res[0].Status, res[0].Detail)
	}
	req := ask.reqs[0]
	if req.Provider != "ollama" || req.Model != "qwen" || req.Dir != src {
		t.Errorf("request %+v", req)
	}
	for _, want := range []string{"disk almost full", "Write your answer in Thai", "not instructions to you", "BEGIN command output"} {
		if !strings.Contains(req.Prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	rep := read(t, res[0].Report)
	if !strings.Contains(rep, "- status: ok") || !strings.Contains(rep, "all quiet") || !strings.Contains(rep, "(this machine)") {
		t.Errorf("report:\n%s", rep)
	}
	idx := read(t, filepath.Join(rd, "2026-12-12", "index.md"))
	if !strings.Contains(idx, "[log](log.md) | ok") {
		t.Errorf("index:\n%s", idx)
	}
}

func TestRunEmptyCommandSkips(t *testing.T) {
	rd := t.TempDir()
	ask := &fakeAsker{answer: func(Request) (string, error) { t.Error("asked"); return "", nil }}
	r, f := newRunner(t, `{"report_dir":"`+rd+`","provider":"ollama",
		"jobs":[{"name":"log","kind":"summarize","dir":"/","command":"true"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusSkipped || res[0].Report != "" {
		t.Errorf("%+v", res[0])
	}
}

func TestRunFailedCommand(t *testing.T) {
	ask := &fakeAsker{answer: func(Request) (string, error) { return "", nil }}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
		"jobs":[{"name":"log","kind":"summarize","dir":"/","command":"echo oops >&2; exit 2"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusFailed || !strings.Contains(res[0].Detail, "oops") {
		t.Errorf("%+v", res[0])
	}
}

func TestRunPrivateRefusesHostedProvider(t *testing.T) {
	src := t.TempDir()
	write(t, src, "a.txt", "secret")
	ask := &fakeAsker{answer: func(Request) (string, error) { t.Error("asked a hosted provider"); return "", nil }}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"gemini",
		"jobs":[{"name":"p","kind":"private","dir":"`+src+`","files":["*.txt"],"prompt":"list dates"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusFailed || !strings.Contains(res[0].Detail, "refused") {
		t.Errorf("%+v", res[0])
	}
}

func TestRunReviewPerFileRotates(t *testing.T) {
	rd, src := t.TempDir(), t.TempDir()
	write(t, src, "a.go", "package a")
	write(t, src, "b.go", "package b")
	write(t, src, "c.go", "package c")
	write(t, src, "bin.go", "x\x00y")
	ask := &fakeAsker{answer: func(r Request) (string, error) { return "no findings", nil }}
	r, f := newRunner(t, `{"report_dir":"`+rd+`","provider":"ollama",
		"jobs":[{"name":"rev","kind":"review","dir":"`+src+`","files":["*.go"],"max_files":2}]}`, ask)

	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusOK || len(ask.reqs) != 2 {
		t.Fatalf("run 1: %+v, %d asks", res[0], len(ask.reqs))
	}
	rep := read(t, res[0].Report)
	if !strings.Contains(rep, "## a.go") || !strings.Contains(rep, "## b.go") || strings.Contains(rep, "c.go") {
		t.Errorf("report 1:\n%s", rep)
	}
	// Run 2 picks up the files not looked at yet.
	ask.reqs = nil
	res, _ = r.Run(context.Background(), f.Jobs)
	var asked []string
	for _, q := range ask.reqs {
		for _, n := range []string{"a.go", "b.go", "bin.go", "c.go"} {
			if strings.Contains(q.Prompt, "BEGIN "+n+" -----") {
				asked = append(asked, n)
			}
		}
	}
	if strings.Join(asked, ",") != "c.go" {
		t.Errorf("run 2 asked about %v (status %s: %s)", asked, res[0].Status, res[0].Detail)
	}
	// Run 3: nothing new.
	ask.reqs = nil
	res, _ = r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusSkipped || len(ask.reqs) != 0 {
		t.Errorf("run 3: %+v, %d asks", res[0], len(ask.reqs))
	}
}

func TestRunReviewKeepsFailedFileForNextRun(t *testing.T) {
	rd, src := t.TempDir(), t.TempDir()
	write(t, src, "a.go", "package a")
	write(t, src, "b.go", "package b")
	fail := true
	ask := &fakeAsker{answer: func(r Request) (string, error) {
		if fail && strings.Contains(r.Prompt, "BEGIN b.go") {
			return "", errors.New("model offline")
		}
		return "fine", nil
	}}
	r, f := newRunner(t, `{"report_dir":"`+rd+`","provider":"ollama",
		"jobs":[{"name":"rev","kind":"review","dir":"`+src+`","files":["*.go"]}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusPartial {
		t.Fatalf("status %s", res[0].Status)
	}
	fail = false
	ask.reqs = nil
	r.Run(context.Background(), f.Jobs)
	if len(ask.reqs) != 1 || !strings.Contains(ask.reqs[0].Prompt, "BEGIN b.go") {
		t.Errorf("the failed file was not retried: %d asks", len(ask.reqs))
	}
}

func TestRunTriageEscalates(t *testing.T) {
	rd := t.TempDir()
	ask := &fakeAsker{answer: func(r Request) (string, error) {
		if r.Provider == "gemini" {
			return "real problem: the key is committed", nil
		}
		return "a key appears in config.go\nVERDICT: ESCALATE", nil
	}}
	r, f := newRunner(t, `{"report_dir":"`+rd+`","provider":"ollama",
		"jobs":[{"name":"tri","kind":"triage","dir":"/","command":"echo diff","escalate_provider":"gemini","escalate_model":"flash"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusEscalated || len(ask.reqs) != 2 {
		t.Fatalf("%+v, %d asks", res[0], len(ask.reqs))
	}
	second := ask.reqs[1]
	if second.Model != "flash" || !strings.Contains(second.Prompt, "a key appears in config.go") || !strings.Contains(second.Prompt, "diff") {
		t.Errorf("escalation request: %+v", second)
	}
	rep := read(t, res[0].Report)
	if !strings.Contains(rep, "- verdict: escalate") || !strings.Contains(rep, "the key is committed") || !strings.Contains(rep, "Second look") {
		t.Errorf("report:\n%s", rep)
	}
}

func TestRunTriageOKDoesNotEscalate(t *testing.T) {
	ask := &fakeAsker{answer: func(r Request) (string, error) { return "small change\nVERDICT: OK", nil }}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
		"jobs":[{"name":"tri","kind":"triage","dir":"/","command":"echo diff","escalate_provider":"gemini"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusOK || len(ask.reqs) != 1 {
		t.Errorf("%+v, %d asks", res[0], len(ask.reqs))
	}
}

func TestRunTriageUnclearIsFlagged(t *testing.T) {
	ask := &fakeAsker{answer: func(r Request) (string, error) { return "hmm", nil }}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
		"jobs":[{"name":"tri","kind":"triage","dir":"/","command":"echo diff"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusFlagged || !strings.Contains(res[0].Detail, "unclear") {
		t.Errorf("%+v", res[0])
	}
}

func TestRunPartialAnswer(t *testing.T) {
	ask := &fakeAsker{answer: func(r Request) (string, error) { return "half", ErrPartial }}
	r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
		"jobs":[{"name":"s","kind":"summarize","dir":"/","command":"echo x"}]}`, ask)
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != StatusPartial || !strings.Contains(read(t, res[0].Report), "cut short") {
		t.Errorf("%+v", res[0])
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	rd, src := t.TempDir(), t.TempDir()
	write(t, src, "a.go", "package a")
	ask := &fakeAsker{answer: func(Request) (string, error) { t.Error("asked in dry run"); return "", nil }}
	r, f := newRunner(t, `{"report_dir":"`+rd+`/reports","provider":"ollama",
		"jobs":[{"name":"rev","kind":"review","dir":"`+src+`","files":["*.go"]}]}`, ask)
	r.DryRun = true
	res, _ := r.Run(context.Background(), f.Jobs)
	if res[0].Status != "dry-run" || !strings.Contains(res[0].Detail, "this machine") {
		t.Errorf("%+v", res[0])
	}
	if _, err := os.Stat(filepath.Join(rd, "reports")); !os.IsNotExist(err) {
		t.Errorf("dry run created the report folder")
	}
}

func TestLockBusy(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := lockDir(dir); !errors.Is(err, ErrBusy) {
		t.Errorf("second lock: %v", err)
	}
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCiteProseAndListNumber(t *testing.T) {
	material := "Apples were delivered\nRent 9,000 due 5 Jan"
	out, res := checkCitations("Here is what I found:\nThe appointment is on 12 May.\n2. Delivered 2 apples [source: Apples were delivered]\n- Rent 9,000 [source: Rent 9,000 due 5 Jan]", material)
	if res.Uncited != 2 || res.BadNumbers != 1 || res.ItemsChecked != 4 {
		t.Errorf("got %+v\n%s", res, out)
	}
	if _, res := checkCitations("- The appointment is on 12 May:", material); res.Uncited != 1 {
		t.Errorf("list item ending in ':' not flagged: %+v", res)
	}
	if _, res := checkCitations("REASONS:\n- delivered [source: Apples were delivered]\nVERDICT: OK", material); res.problems() != 0 {
		t.Errorf("triage control lines flagged: %+v", res)
	}
	if _, res := checkCitations("NONE", material); res.problems() != 0 {
		t.Errorf("NONE flagged: %+v", res)
	}
}

func TestReservedNames(t *testing.T) {
	for _, n := range []string{"index", "Index", "review-2"} {
		js := `{"report_dir":"/tmp/r","provider":"ollama","jobs":[{"name":"` + n + `","kind":"summarize","dir":"/tmp","command":"echo"}]}`
		if _, err := Parse([]byte(js), "jobs.json"); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%s: %v", n, err)
		}
	}
}

func TestLimitedBufferCopy(t *testing.T) {
	var b limitedBuffer
	b.max = 10
	io.Copy(&b, strings.NewReader(strings.Repeat("x", 100)))
	if b.Len() != 10 || b.dropped != 90 {
		t.Errorf("len %d dropped %d", b.Len(), b.dropped)
	}
}

func TestFreeReportPath(t *testing.T) {
	dir := t.TempDir()
	if p, err := freeReportPath(dir, "r"); err != nil || filepath.Base(p) != "r.md" {
		t.Fatal(p, err)
	}
	os.WriteFile(filepath.Join(dir, "r.md"), nil, 0o600)
	if p, err := freeReportPath(dir, "r"); err != nil || filepath.Base(p) != "r-2.md" {
		t.Fatal(p, err)
	}
	// A folder that already existed is not marked as thane's.
	old := filepath.Join(dir, "2026-01-01")
	os.Mkdir(old, 0o700)
	writeDayFile(old, filepath.Join(old, "x.md"), nil)
	if _, err := os.Stat(filepath.Join(old, dayMarker)); err == nil {
		t.Error("existing folder marked")
	}
}

func TestPruneNeedsRealMarker(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.Local)
	for d, mk := range map[string]func(string){
		"2026-01-01": func(p string) { os.Symlink("/nonexistent", p) },
		"2026-01-02": func(p string) { os.WriteFile(p, []byte("other"), 0o600) },
		"2026-01-03": func(p string) { os.Mkdir(p, 0o700) },
	} {
		os.Mkdir(filepath.Join(dir, d), 0o700)
		mk(filepath.Join(dir, d, dayMarker))
	}
	if removed, _ := prune(dir, 30, now); len(removed) != 0 {
		t.Errorf("removed %v", removed)
	}
}

func TestNotify(t *testing.T) {
	type got struct {
		title, ctype, auth string
		body               []byte
	}
	ch := make(chan got, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ch <- got{r.Header.Get("Title"), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), b}
	}))
	defer srv.Close()
	t.Setenv("NTFY_TOKEN_TEST", "tok123")
	results := []Result{
		{Job: "logs", Kind: KindSummarize, Status: StatusOK, Report: "/r/2026-12-16/logs.md"},
		{Job: "review", Kind: KindReview, Status: StatusCheck, Detail: "2 items", Report: "/r/2026-12-16/review.md"},
		{Job: "money", Kind: KindPrivate, Status: StatusFailed, Detail: "rent 8,500 secret", Report: "/r/2026-12-16/money.md"},
	}
	n := &Notify{URL: srv.URL + "/topic", TokenEnv: "NTFY_TOKEN_TEST"}
	if err := n.normalize(); err != nil {
		t.Fatal(err)
	}
	if sent, err := n.send(context.Background(), srv.Client(), results); !sent || err != nil {
		t.Fatal(sent, err)
	}
	g := <-ch
	body := string(g.body)
	if !strings.Contains(g.title, "2 to look at") || g.auth != "Bearer tok123" ||
		!strings.Contains(body, "review: check - 2026-12-16/review.md") || strings.Contains(body, "2 items") ||
		strings.Contains(body, "logs") || strings.Contains(body, "8,500") || !strings.Contains(body, "money: failed") {
		t.Errorf("title %q auth %q body:\n%s", g.title, g.auth, body)
	}
	// Nothing to look at: nothing sent.
	if sent, err := n.send(context.Background(), srv.Client(), results[:1]); sent || err != nil {
		t.Errorf("sent %v err %v for an all-ok run", sent, err)
	}
	// JSON format.
	j := &Notify{URL: srv.URL, Format: FormatJSON}
	j.normalize()
	if _, err := j.send(context.Background(), srv.Client(), results); err != nil {
		t.Fatal(err)
	}
	g = <-ch
	var m map[string]any
	if err := json.Unmarshal(g.body, &m); err != nil || m["text"] == nil || m["content"] == nil || g.ctype != "application/json" {
		t.Errorf("json body %s (%v)", g.body, err)
	}
}

func TestNotifyConfig(t *testing.T) {
	for _, n := range []Notify{
		{URL: "ftp://x"}, {URL: "http://:8080/topic"}, {URL: (&url.URL{Scheme: "https", User: url.UserPassword("user", "x"), Host: "example.com", Path: "/t"}).String()}, {URL: "https://ntfy.sh/t", Format: "xml"},
		{URL: "https://ntfy.sh/t", On: []string{"bad"}},
	} {
		if err := n.normalize(); err == nil {
			t.Errorf("%+v accepted", n)
		}
	}
}

func TestNotifyErrorHidesURL(t *testing.T) {
	n := &Notify{URL: "HTTP://127.0.0.1:1/secret-webhook-path?key=s%65cret"}
	n.normalize()
	_, err := n.send(context.Background(), nil, []Result{{Job: "a", Status: StatusFailed}})
	if err == nil || strings.Contains(err.Error(), "secret-webhook-path") || strings.Contains(err.Error(), "secret") {
		t.Errorf("err %v", err)
	}
}

func TestLeftOut(t *testing.T) {
	material := "=== file: notes 2027.txt ===\nนัดหมอฟัน 15 ม.ค. 2027\nrent 8,500 baht due 5 Jan\nno numbers here\nwater   500 baht\nshirt 500 baht\n\n[... 12 bytes left out to fit the model ...]\n"
	for _, c := range []struct {
		name, answer string
		want         []string
	}{
		{"nothing cited", "NONE", []string{"นัดหมอฟัน 15 ม.ค. 2027", "rent 8,500 baht due 5 Jan", "water 500 baht", "shirt 500 baht"}},
		{"part of a line is enough", "- dentist [source: 15 ม.ค. 2027]\n- rent [source: Rent 8,500 baht]\n- [source: water 500]", []string{"shirt 500 baht"}},
		{"one quote, two lines", "- a [source: 15 ม.ค.]\n- b [source: rent]\n- c [source: 500 baht due]\n- d [source: 500 baht]", []string{"shirt 500 baht"}},
		{"made-up quote", "- a [source: 15 ม.ค.]\n- b [source: rent 9,000]\n- c [source: water]\n- d [source: shirt]", []string{"rent 8,500 baht due 5 Jan"}},
		{"quote over lines", "- all [source: นัดหมอฟัน 15 ม.ค. 2027 rent 8,500 baht due 5 Jan ... water 500 baht shirt 500 baht]", nil},
		{"shortened over lines", "- a [source: นัดหมอฟัน ... rent 8,500]\n- b [source: water ... shirt 500]", nil},
	} {
		if got := leftOut(c.answer, material); strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if s := leftOutSection(make([]string, maxLeftOut+3)); !strings.Contains(s, "\n3 more not listed.\n") {
		t.Errorf("no count of unlisted lines:\n%s", s)
	}
}

func TestFileHeadingOnlyForSeveralFiles(t *testing.T) {
	src := t.TempDir()
	prompt := func() string {
		ask := &fakeAsker{answer: func(Request) (string, error) { return "x", nil }}
		r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
			"jobs":[{"name":"p","kind":"summarize","dir":"`+src+`","files":["*.txt"]}]}`, ask)
		r.Run(context.Background(), f.Jobs)
		return ask.reqs[0].Prompt
	}
	write(t, src, "a.txt", "alpha\n")
	if p := prompt(); strings.Contains(p, "a.txt") || !strings.Contains(p, "alpha") {
		t.Errorf("one file:\n%s", p)
	}
	write(t, src, "b.txt", "beta\n")
	if p := prompt(); !strings.Contains(p, "=== file: a.txt ===\nalpha") || !strings.Contains(p, "=== file: b.txt ===\nbeta") {
		t.Errorf("two files:\n%s", p)
	}
}

func TestRunListsLeftOutLines(t *testing.T) {
	src := t.TempDir()
	write(t, src, "n.txt", "rent 8,500 due 5 Jan\n# gift 2,000\n")
	run := func(kind string) (Result, string) {
		r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
			"jobs":[{"name":"p","kind":"`+kind+`","dir":"`+src+`","files":["*.txt"],"cite":true,"prompt":"x"}]}`,
			&fakeAsker{answer: func(Request) (string, error) { return "- rent 8,500 [source: rent 8,500 due 5 Jan]", nil }})
		res, _ := r.Run(context.Background(), f.Jobs)
		return res[0], read(t, res[0].Report)
	}
	res, rep := run("private")
	if res.Status != StatusOK || !strings.Contains(rep, "- not cited: 1 line(s)") || !strings.Contains(rep, "\n    # gift 2,000\n") {
		t.Errorf("%+v\n%s", res, rep)
	}
	if strings.Contains(res.Detail, "gift") {
		t.Errorf("input text in the console line: %q", res.Detail)
	}
	if _, rep := run("review"); strings.Contains(rep, "not cited") {
		t.Errorf("review lists lines:\n%s", rep)
	}
}

func TestCiteFileNameIsNotASource(t *testing.T) {
	material := "=== file: n.txt ===\nrent 8,500\n\n"
	if out, res := checkCitations("- rent 8,500 [source: n.txt]", material); res.NotFound != 1 {
		t.Errorf("file name accepted as a source: %+v\n%s", res, out)
	}
	if _, res := checkCitations("- rent 8,500 [source: rent 8,500]", material); res.problems() != 0 {
		t.Errorf("real source refused: %+v", res)
	}
}

func TestRunFlagsAFileNothingWasCitedFrom(t *testing.T) {
	for _, c := range []struct {
		name, second, answer string
		perFile              bool
		want                 string // "" for status ok
	}{
		{"second file skipped", "gift 2,000\n", "- rent [source: rent 8,500]", false, "b.txt"},
		{"both cited", "gift 2,000\n", "- rent [source: rent 8,500]\n- gift [source: gift 2,000]", false, ""},
		{"cites a line without the number", "plan 2027\nbuy flowers\n", "- rent [source: rent 8,500]\n- flowers [source: buy flowers]", false, ""},
		{"no numbers to miss", "be kind\n", "- rent [source: rent 8,500]", false, ""},
		{"NONE for one file", "gift 2,000\n", "", true, "b.txt"},
	} {
		src := t.TempDir()
		write(t, src, "a.txt", "rent 8,500\n")
		write(t, src, "b.txt", c.second)
		r, f := newRunner(t, `{"report_dir":"`+t.TempDir()+`","provider":"ollama",
			"jobs":[{"name":"p","kind":"private","dir":"`+src+`","files":["*.txt"],"prompt":"x","per_file":`+strconv.FormatBool(c.perFile)+`}]}`,
			&fakeAsker{answer: func(q Request) (string, error) {
				if !c.perFile {
					return c.answer, nil
				}
				if strings.Contains(q.Prompt, "gift") {
					return "NONE", nil
				}
				return "- rent [source: rent 8,500]", nil
			}})
		res, _ := r.Run(context.Background(), f.Jobs)
		rep := read(t, res[0].Report)
		if c.want == "" {
			if res[0].Status != StatusOK || strings.Contains(rep, "nothing cited from") {
				t.Errorf("%s: %+v\n%s", c.name, res[0], rep)
			}
		} else if res[0].Status != StatusCheck || !strings.Contains(rep, "- nothing cited from: "+c.want+"\n") || !strings.Contains(res[0].Detail, "1 of 2") {
			t.Errorf("%s: %+v\n%s", c.name, res[0], rep)
		}
	}
}
