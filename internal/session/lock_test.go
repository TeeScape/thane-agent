package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// liveOtherPID is a process that is alive for the whole test and is not
// this one: the parent (go test).
func liveOtherPID(t *testing.T) int {
	t.Helper()
	pid := os.Getppid()
	if pid <= 1 || !processAlive(pid) {
		t.Skip("no live parent process to stand in for another thane")
	}
	return pid
}

// deadPID is the pid of a process that has exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Skip("cannot start a child process:", err)
	}
	pid := cmd.Process.Pid
	if processAlive(pid) {
		t.Skip("pid reused already")
	}
	return pid
}

func writeLock(t *testing.T, dir, id, content string) string {
	t.Helper()
	path := filepath.Join(dir, id+".lock")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func lockPID(t *testing.T, dir, id string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, id+".lock"))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return n
}

func TestProcessAlive(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("this process is not alive")
	}
	for _, pid := range []int{0, -1} {
		if processAlive(pid) {
			t.Fatalf("processAlive(%d)", pid)
		}
	}
	if pid := deadPID(t); processAlive(pid) {
		t.Fatalf("exited process %d alive", pid)
	}
}

func TestLockTakenOnFirstSaveAndReleased(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	r := newRec(t, dir, t.TempDir())
	if err := r.Save(convo("x")); err != nil {
		t.Fatal(err)
	}
	id := r.CurrentID()
	lock := filepath.Join(dir, id+".lock")
	st, err := os.Stat(lock)
	if err != nil || st.Mode().Perm() != 0o600 || lockPID(t, dir, id) != os.Getpid() {
		t.Fatalf("lock %v %v pid %d", st, err, lockPID(t, dir, id))
	}
	r.New() // releases the old session
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("New kept the lock: %v", err)
	}
	if err := r.Save(convo("y")); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil { // idempotent
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, r.CurrentID()+".lock")); !os.IsNotExist(err) {
		t.Fatalf("Close kept the lock: %v", err)
	}
}

// TestResumeForksSessionOfLiveProcess: `thane -c` while another thane still
// works on the session must not let the two overwrite each other.
func TestResumeForksSessionOfLiveProcess(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	a := newRec(t, dir, ws)
	a.now = clock(t0)
	if err := a.Save(convo("task", "working")); err != nil {
		t.Fatal(err)
	}
	orig := a.CurrentID()
	before, _ := os.ReadFile(filepath.Join(dir, orig+".json"))
	other := liveOtherPID(t)
	writeLock(t, dir, orig, strconv.Itoa(other)+"\n") // as if another thane held it

	b := newRec(t, dir, ws)
	b.now = clock(t0.Add(time.Hour))
	h, err := b.Resume(orig)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 2 || h[0].Text() != "task" {
		t.Fatalf("history %+v", h)
	}
	from, pid, ok := b.ForkedFrom()
	if !ok || from != orig || pid != other || b.CurrentID() == orig || !idRE.MatchString(b.CurrentID()) {
		t.Fatalf("ForkedFrom %q %d %v, current %q", from, pid, ok, b.CurrentID())
	}
	if err := b.Save(convo("task", "working", "more", "done")); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, orig+".json"))
	if string(after) != string(before) {
		t.Fatal("the other process's session file was overwritten")
	}
	l, _ := b.List()
	if len(l) != 2 || l[0].ID != b.CurrentID() || l[0].Messages != 4 || l[0].Title != "task" {
		t.Fatalf("list %+v", l)
	}
	if lockPID(t, dir, orig) != other || lockPID(t, dir, b.CurrentID()) != os.Getpid() {
		t.Fatal("locks")
	}
	// Closing the fork leaves the other process's lock alone.
	b.Close()
	if lockPID(t, dir, orig) != other {
		t.Fatal("released another process's lock")
	}
}

// TestResumeTakesOverStaleLock: a crashed thane must not leave its session
// unresumable.
func TestResumeTakesOverStaleLock(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	a := newRec(t, dir, ws)
	if err := a.Save(convo("task")); err != nil {
		t.Fatal(err)
	}
	orig := a.CurrentID()
	writeLock(t, dir, orig, strconv.Itoa(deadPID(t))+"\n")

	b := newRec(t, dir, ws)
	if _, err := b.Resume(orig); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := b.ForkedFrom(); ok || b.CurrentID() != orig || lockPID(t, dir, orig) != os.Getpid() {
		t.Fatalf("stale lock not taken over: current %q lock pid %d", b.CurrentID(), lockPID(t, dir, orig))
	}

	// An empty lock (owner between create and write) is held only briefly.
	b.New()
	path := writeLock(t, dir, orig, "")
	c := newRec(t, dir, ws)
	if _, err := c.Resume(orig); err != nil {
		t.Fatal(err)
	}
	if from, _, ok := c.ForkedFrom(); !ok || from != orig {
		t.Fatal("a fresh lock without a pid must count as held")
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(orig); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.ForkedFrom(); ok || c.CurrentID() != orig {
		t.Fatal("an old lock without a pid must be stale")
	}
}

func TestResumeMovesLock(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	r := newRec(t, dir, ws)
	r.now = clock(t0)
	if err := r.Save(convo("one")); err != nil {
		t.Fatal(err)
	}
	first := r.CurrentID()
	r.New()
	if err := r.Save(convo("two")); err != nil {
		t.Fatal(err)
	}
	second := r.CurrentID()
	if _, err := r.Resume(first); err != nil {
		t.Fatal(err)
	}
	if lockPID(t, dir, first) != os.Getpid() || lockPID(t, dir, second) != 0 {
		t.Fatal("resume must take the new lock and release the old one")
	}
	// Resuming the session this Recorder holds is not a fork.
	if _, err := r.Resume(first); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := r.ForkedFrom(); ok || r.CurrentID() != first {
		t.Fatal("resuming the own session forked")
	}
}

// TestSaveNeverOverwritesLiveLockedSession: if the current id turns out to
// be held by another live process when saving, the save goes to a new id.
func TestSaveNeverOverwritesLiveLockedSession(t *testing.T) {
	dir := t.TempDir()
	r := newRec(t, dir, t.TempDir())
	r.now = clock(t0)
	id := r.CurrentID()
	other := liveOtherPID(t)
	writeLock(t, dir, id, strconv.Itoa(other))
	if err := r.Save(convo("x")); err != nil {
		t.Fatal(err)
	}
	if r.CurrentID() == id {
		t.Fatal("saved under an id another process holds")
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
		t.Fatal("wrote the locked id")
	}
	if from, pid, ok := r.ForkedFrom(); !ok || from != id || pid != other {
		t.Fatalf("ForkedFrom %q %d %v", from, pid, ok)
	}
}

// TestResumeReadsHistoryAfterTakingLock: the owner may save its last turns
// and exit while another process resumes the session. The history must be
// read after the lock is taken, or the resuming process holds the session
// with an older copy and its next Save erases those turns.
func TestResumeReadsHistoryAfterTakingLock(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	a := newRec(t, dir, ws)
	a.now = clock(t0)
	if err := a.Save(convo("task")); err != nil {
		t.Fatal(err)
	}
	id := a.CurrentID()
	file := filepath.Join(dir, id+".json")
	early, _ := os.ReadFile(file)
	if err := a.Save(convo("task", "working", "last turn")); err != nil {
		t.Fatal(err)
	}
	final, _ := os.ReadFile(file)
	a.Close()
	// The owner, another live process, has saved only the early history.
	if err := os.WriteFile(file, early, 0o600); err != nil {
		t.Fatal(err)
	}
	lock := writeLock(t, dir, id, strconv.Itoa(liveOtherPID(t)))
	// It saves its last turns and exits while this process resumes.
	testHookAcquire = func(string) {
		testHookAcquire = nil
		if err := os.WriteFile(file, final, 0o600); err != nil {
			t.Error(err)
		}
		os.Remove(lock)
	}
	t.Cleanup(func() { testHookAcquire = nil })

	b := newRec(t, dir, ws)
	h, err := b.Resume(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, forked := b.ForkedFrom(); forked || b.CurrentID() != id || lockPID(t, dir, id) != os.Getpid() {
		t.Fatalf("want the session taken over: current %q", b.CurrentID())
	}
	if len(h) != 3 || h[2].Text() != "last turn" {
		t.Fatalf("resumed an old copy of the history (%d messages); the next Save would erase the owner's last turns", len(h))
	}
}

// TestResumeFailureLeavesNoLock: a session that cannot be loaded is not
// resumed, so the lock taken to read it is given back and the current
// session stays as it was.
func TestResumeFailureLeavesNoLock(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	r := newRec(t, dir, ws)
	r.now = clock(t0)
	if err := r.Save(convo("good")); err != nil {
		t.Fatal(err)
	}
	cur := r.CurrentID()
	bad := "20261210-000000-dead"
	broken := `{"meta":{"version":1,"id":"` + bad + `","workspace":` + strconv.Quote(r.workspace) + `},"messages":5}`
	if err := os.WriteFile(filepath.Join(dir, bad+".json"), []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resume(bad); err == nil {
		t.Fatal("resumed a broken session")
	}
	if _, err := os.Stat(filepath.Join(dir, bad+".lock")); !os.IsNotExist(err) {
		t.Fatalf("lock of the broken session left behind: %v", err)
	}
	if r.CurrentID() != cur || lockPID(t, dir, cur) != os.Getpid() {
		t.Fatal("a failed Resume changed the current session or its lock")
	}
}

// TestLockWithOutOfRangePIDGoesStale: kill(2) takes a 32-bit pid, so a
// larger number is truncated (4294967295 becomes -1, which probes every
// process and always "succeeds"). Such a lock is garbage, stale after the
// grace period, never held forever.
func TestLockWithOutOfRangePIDGoesStale(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	a := newRec(t, dir, ws)
	if err := a.Save(convo("task")); err != nil {
		t.Fatal(err)
	}
	id := a.CurrentID()
	a.Close()
	path := writeLock(t, dir, id, "4294967295\n")
	if pid, _, err := readLock(path); err != nil || pid != 0 {
		t.Fatalf("readLock = %d, %v; want no pid", pid, err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	b := newRec(t, dir, ws)
	if _, err := b.Resume(id); err != nil {
		t.Fatal(err)
	}
	if _, _, forked := b.ForkedFrom(); forked || b.CurrentID() != id || lockPID(t, dir, id) != os.Getpid() {
		t.Fatal("a garbage lock must go stale and be taken over")
	}
}
