package shell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/tools"
)

func newTool(t *testing.T) (tools.Tool, *tools.Workspace) {
	t.Helper()
	ws, err := tools.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(ws, 30*time.Second), ws
}

func args(t *testing.T, command string, timeout float64) json.RawMessage {
	t.Helper()
	m := map[string]any{"command": command}
	if timeout != 0 {
		m["timeout_sec"] = timeout
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// groupGone reports whether no process is left in process group pgid.
func groupGone(pgid int) bool {
	return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}

// readPID reads a pid the command wrote to a file.
func readPID(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("bad pid %q", b)
	}
	return pid
}

func TestSpec(t *testing.T) {
	tool, _ := newTool(t)
	s := tool.Spec()
	if s.Name != "bash" {
		t.Fatalf("name %q", s.Name)
	}
	var schema map[string]any
	if err := json.Unmarshal(s.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	if req, _ := schema["required"].([]any); len(req) != 1 || req[0] != "command" {
		t.Fatalf("required = %v", schema["required"])
	}
}

func TestExitCodes(t *testing.T) {
	tool, _ := newTool(t)
	ctx := context.Background()
	cases := []struct {
		cmd     string
		want    string
		isError bool
	}{
		{"echo hello", "hello\n[exit code 0]", false},
		{"true", "(no output)\n[exit code 0]", false},
		{"exit 3", "(no output)\n[exit code 3]", true},
		{"echo oops >&2; exit 1", "oops\n[exit code 1]", true},
		{"printf 'no newline'", "no newline\n[exit code 0]", false},
		{"kill -SEGV $$", "(no output)\n[killed by signal segmentation fault]", true},
	}
	for _, c := range cases {
		r := tool.Run(ctx, args(t, c.cmd, 0))
		if r.Output != c.want || r.IsError != c.isError {
			t.Errorf("%q: got (%q, %v), want (%q, %v)", c.cmd, r.Output, r.IsError, c.want, c.isError)
		}
	}
}

func TestEnvironmentAndPlacement(t *testing.T) {
	tool, ws := newTool(t)
	ctx := context.Background()

	r := tool.Run(ctx, args(t, "pwd", 0))
	if got := strings.TrimSuffix(r.Output, "\n[exit code 0]"); got != ws.Root {
		t.Errorf("pwd = %q, want %q", got, ws.Root)
	}

	r = tool.Run(ctx, args(t, `echo "$THANE $PAGER $GIT_PAGER $GIT_TERMINAL_PROMPT"`, 0))
	if !strings.HasPrefix(r.Output, "1 cat cat 0\n") {
		t.Errorf("env: %q", r.Output)
	}

	// stdin is /dev/null: cat ends at once, read gets nothing.
	r = tool.Run(ctx, args(t, `cat; read x; echo "[$x]"`, 0))
	if !strings.HasPrefix(r.Output, "[]\n") {
		t.Errorf("stdin: %q", r.Output)
	}

	// The shell leads its own process group (and session).
	r = tool.Run(ctx, args(t, `[ "$(ps -o pgid= -p $$ | tr -d ' ')" = "$$" ] && echo own-group`, 0))
	if !strings.HasPrefix(r.Output, "own-group\n") {
		t.Errorf("process group: %q", r.Output)
	}
}

func TestOutputOrder(t *testing.T) {
	tool, _ := newTool(t)
	r := tool.Run(context.Background(), args(t, "echo one; echo two >&2; echo three", 0))
	if r.Output != "one\ntwo\nthree\n[exit code 0]" {
		t.Errorf("got %q", r.Output)
	}
}

func TestOutputCap(t *testing.T) {
	tool, _ := newTool(t)
	r := tool.Run(context.Background(), args(t, "seq 1 200000", 0))
	if r.IsError {
		t.Fatalf("unexpected error result: %q", r.Output[:100])
	}
	if len(r.Output) > tools.MaxOutput {
		t.Errorf("output is %d bytes, over %d", len(r.Output), tools.MaxOutput)
	}
	if !strings.HasPrefix(r.Output, "1\n2\n3\n") {
		t.Errorf("head missing: %q", r.Output[:20])
	}
	if !strings.HasSuffix(r.Output, "199999\n200000\n[exit code 0]") {
		t.Errorf("tail missing: %q", r.Output[len(r.Output)-40:])
	}
	if !strings.Contains(r.Output, " bytes omitted] …\n") {
		t.Error("no omission note")
	}
}

func TestTimeoutKillsWholeGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	start := time.Now()
	o, err := execute(context.Background(), dir, "echo $$ > pid; sleep 30 & sleep 30", 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	if !o.timedOut {
		t.Error("not marked timed out")
	}
	if pgid := readPID(t, pidFile); !groupGone(pgid) {
		syscall.Kill(-pgid, syscall.SIGKILL)
		t.Error("processes left behind in the group")
	}
	r := o.result(300 * time.Millisecond)
	if !r.IsError || !strings.HasSuffix(r.Output, "[timed out after 300ms]") {
		t.Errorf("result %q", r.Output)
	}
}

func TestTimeoutThroughRun(t *testing.T) {
	tool, _ := newTool(t)
	start := time.Now()
	r := tool.Run(context.Background(), args(t, "echo started; sleep 30", 1))
	if d := time.Since(start); d > 6*time.Second {
		t.Errorf("took %v", d)
	}
	if !r.IsError || r.Output != "started\n[timed out after 1s]" {
		t.Errorf("got %q", r.Output)
	}
}

func TestSIGTERMIgnoredEscalatesToSIGKILL(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	// Ignored signals are inherited, so sleep ignores SIGTERM too.
	o, err := execute(context.Background(), dir, "echo $$ > pid; trap '' TERM; sleep 30", 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < killGrace || d > killGrace+4*time.Second {
		t.Errorf("took %v, want about %v", d, killGrace)
	}
	if !o.timedOut {
		t.Error("not marked timed out")
	}
	if pgid := readPID(t, filepath.Join(dir, "pid")); !groupGone(pgid) {
		syscall.Kill(-pgid, syscall.SIGKILL)
		t.Error("processes left behind")
	}
}

func TestCancel(t *testing.T) {
	tool, _ := newTool(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	r := tool.Run(ctx, args(t, "sleep 30 & sleep 30", 0))
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	if !r.IsError || !strings.HasSuffix(r.Output, "[cancelled]") {
		t.Errorf("got %q", r.Output)
	}
}

func TestAlreadyCancelledDoesNotRun(t *testing.T) {
	tool, ws := newTool(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := tool.Run(ctx, args(t, "touch ran", 0))
	if !r.IsError || !strings.HasSuffix(r.Output, "[cancelled]") {
		t.Errorf("got %q", r.Output)
	}
	if _, err := os.Stat(filepath.Join(ws.Root, "ran")); err == nil {
		t.Error("the command ran after cancellation")
	}
}

func TestStrayBackgroundProcessIsStopped(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	// The background sleep keeps the output pipe open after the shell exits.
	o, err := execute(context.Background(), dir, "echo $$ > pid; sleep 30 & echo done", 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > strayGrace+4*time.Second {
		t.Errorf("took %v", d)
	}
	if !o.stray || o.timedOut || o.exitCode != 0 {
		t.Errorf("outcome %+v", o)
	}
	if pgid := readPID(t, filepath.Join(dir, "pid")); !groupGone(pgid) {
		syscall.Kill(-pgid, syscall.SIGKILL)
		t.Error("stray process left behind")
	}
	r := o.result(20 * time.Second)
	if r.IsError || !strings.HasPrefix(r.Output, "done\n[exit code 0]\n[background processes") {
		t.Errorf("result %q", r.Output)
	}
}

func TestRedirectedBackgroundProcessKeepsRunning(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	o, err := execute(context.Background(), dir, "sleep 30 > /dev/null 2>&1 & echo $! > bgpid; echo ok", 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	pid := readPID(t, filepath.Join(dir, "bgpid"))
	defer syscall.Kill(pid, syscall.SIGKILL)
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v: should not wait for a detached job", d)
	}
	if o.stray || o.output != "ok\n" {
		t.Errorf("outcome %+v", o)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("background job should still run: %v", err)
	}
}

func TestBadInput(t *testing.T) {
	tool, _ := newTool(t)
	ctx := context.Background()
	bad := []string{
		`{}`,
		`{"command": "   "}`,
		`{"command": 5}`,
		`[]`,
		`{"command": "echo hi", "timeout_sec": -1}`,
		`{"command": "echo \u001b[2K hidden"}`,
		`{"command": "echo safe\r rm -rf ~"}`,
		`{"command": "echo \u202e txt.exe"}`,
		`{"command": "echo a\u0000b"}`,
	}
	for _, in := range bad {
		if _, err := tool.Preview(ctx, json.RawMessage(in)); err == nil {
			t.Errorf("Preview(%s): no error", in)
		}
		if r := tool.Run(ctx, json.RawMessage(in)); !r.IsError {
			t.Errorf("Run(%s): not an error: %q", in, r.Output)
		}
	}
	// encoding/json already replaces invalid UTF-8 with U+FFFD; the check
	// in checkCommand is a second line of defence.
	if err := checkCommand("echo \xff"); err == nil {
		t.Error("invalid UTF-8 accepted")
	}
}

func TestNilWorkspace(t *testing.T) {
	r := New(nil, 0).Run(context.Background(), args(t, "echo hi", 0))
	if !r.IsError {
		t.Errorf("got %q", r.Output)
	}
}

func TestTimeoutSelection(t *testing.T) {
	tl := New(nil, 0).(*bashTool)
	if tl.defaultTimeout != fallbackTimeout {
		t.Errorf("default %v", tl.defaultTimeout)
	}
	if New(nil, time.Hour).(*bashTool).defaultTimeout != maxTimeout {
		t.Error("default not capped")
	}
	cases := map[float64]time.Duration{
		0:    fallbackTimeout,
		5:    5 * time.Second,
		0.2:  time.Second,
		600:  maxTimeout,
		1e12: maxTimeout,
	}
	for in, want := range cases {
		if got := tl.timeout(in); got != want {
			t.Errorf("timeout(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestPreview(t *testing.T) {
	tool, _ := newTool(t)
	ctx := context.Background()

	p, err := tool.Preview(ctx, args(t, "go test ./...", 0))
	if err != nil {
		t.Fatal(err)
	}
	want := tools.Preview{Risk: tools.RiskExec, Summary: "run: go test ./...", Detail: "go test ./...", SessionKey: "bash:go test"}
	if p != want {
		t.Errorf("got %+v", p)
	}

	p, _ = tool.Preview(ctx, args(t, "rm -rf ~", 0))
	if !p.Sensitive || !strings.HasPrefix(p.Summary, "DANGEROUS: run: rm -rf ~") || !strings.Contains(p.Detail, "\n# thane: ") {
		t.Errorf("dangerous: %+v", p)
	}
	p, _ = tool.Preview(ctx, args(t, "cat .env", 0))
	if !p.Sensitive || p.Summary != "SECRETS: run: cat .env" {
		t.Errorf("secrets: %+v", p)
	}

	long := strings.Repeat("x", 150)
	p, _ = tool.Preview(ctx, args(t, "echo "+long, 0))
	if n := len([]rune(p.Summary)); n != len("run: ")+100 || !strings.HasSuffix(p.Summary, "…") {
		t.Errorf("long summary (%d runes): %q", n, p.Summary)
	}
	p, _ = tool.Preview(ctx, args(t, "echo one\necho two", 0))
	if p.Summary != "run: echo one …" || p.Detail != "echo one\necho two" {
		t.Errorf("multi-line: %+v", p)
	}
}

// TestPreviewAlwaysDoesNotCoverHiddenCommands reproduces the review's
// scenarios through Preview: after "always" for the first command of each
// pair, the second must not match its session key (B1/C1, C4), and the git
// forms must be Sensitive so that they ask even in yolo mode.
func TestPreviewAlwaysDoesNotCoverHiddenCommands(t *testing.T) {
	tool, _ := newTool(t)
	ctx := context.Background()
	pairs := []struct {
		approved, attack string
		sensitive        bool
	}{
		{"git grep foo", `git grep --open-files-in-pager="touch /tmp/m" foo`, true},
		{"git grep foo", `git grep "-Otouch /tmp/m" -l x`, true},
		{"git log -1", "git log -1 --format='[core]%n%x09fsmonitor = touch /tmp/x' --output=/tmp/gitconfig", true},
		{"git show", "git show --output=/tmp/x", true},
		{"git fetch origin", "git fetch --upload-pack='touch /tmp/m' .", true},
		{"git submodule status", "git submodule foreach 'touch /tmp/m'", true},
		{"git rebase main", "git rebase --exec 'touch /tmp/m' main", true},
		{"git config user.name", "git config --global core.fsmonitor 'touch /tmp/m'", true},
		{"go env GOPATH", "go env -w GOFLAGS=-toolexec=/tmp/x", true},
		{"go vet ./...", "go vet -vettool=/tmp/x ./...", false},
		{"rg foo", "rg --pre /tmp/x foo", false},
		{"python3 scripts/check.py", "python3 x.py", false},
	}
	for _, c := range pairs {
		a, err := tool.Preview(ctx, args(t, c.approved, 0))
		if err != nil {
			t.Fatal(err)
		}
		b, err := tool.Preview(ctx, args(t, c.attack, 0))
		if err != nil {
			t.Fatal(err)
		}
		if a.SessionKey == b.SessionKey {
			t.Errorf("%q shares the key %q of %q", c.attack, b.SessionKey, c.approved)
		}
		if c.sensitive && !b.Sensitive {
			t.Errorf("%q is not Sensitive: %+v", c.attack, b)
		}
	}

	// C2: printing a secret variable by name asks and offers no "always".
	p, _ := tool.Preview(ctx, args(t, "declare -p ZZ_DUMMY_API_KEY", 0))
	if !p.Sensitive || !strings.HasPrefix(p.Summary, "SECRETS: ") {
		t.Errorf("declare -p: %+v", p)
	}
}

// TestPreviewAlwaysDoesNotCoverNamedCode: re-check of B1/C1/C4 through
// Preview. After "always" for the first command of each pair, the second
// (which installs or runs other code, or writes a checkout anywhere) must
// not match its key. The credential printers may share a generic key
// (bash:security) but must be Sensitive, which always asks.
func TestPreviewAlwaysDoesNotCoverNamedCode(t *testing.T) {
	tool, _ := newTool(t)
	ctx := context.Background()
	pairs := []struct {
		approved, attack string
		sensitive        bool
	}{
		{"npm install", "npm install evil-pkg", false},
		{"pip install --upgrade", "pip install evil", false},
		{"make test", "make test deploy", false},
		{"python3 -m pip list", "python3 -m pip install evil", false},
		{"python3 -m cProfile bench.py", "python3 -m cProfile evil.py", false},
		{"docker exec ctr ls", "docker exec ctr rm -rf /data", false},
		{"docker compose up -d", "docker compose exec app rm -rf /app", false},
		{"go tool cover", "go tool evil", false},
		{"go run main.go", "go run main.go evil.go", false},
		{"git worktree list", "git worktree add ~/.config/git evil", false},
		{"git clone https://example.com/r", "git clone https://example.com/r ~/.config/git", false},
		{"caffeinate -i make", "caffeinate -i sh -c x", false},
		{"xcrun --show-sdk-path", "xcrun sh -c x", false},
		{"scp a host:b", "scp -S ./evil a host:b", false},
		{"gh pr list", "gh alias set --shell x 'touch /tmp/m'", false},
		{"gh pr list", "gh extension install o/gh-x", false},
		{"security -q list-keychains", "security -q find-generic-password -w -s x", true},
		{"git --no-pager log -1", "git --no-pager credential fill", true},
	}
	for _, c := range pairs {
		a, err := tool.Preview(ctx, args(t, c.approved, 0))
		if err != nil {
			t.Fatal(err)
		}
		b, err := tool.Preview(ctx, args(t, c.attack, 0))
		if err != nil {
			t.Fatal(err)
		}
		if c.sensitive {
			if !b.Sensitive {
				t.Errorf("%q is not Sensitive: %+v", c.attack, b)
			}
		} else if a.SessionKey == b.SessionKey {
			t.Errorf("%q shares the key %q of %q", c.attack, b.SessionKey, c.approved)
		}
	}
}
