package session

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A process that owns a session holds an advisory lock on it: the file
// <dir>/<id>.lock, created with O_EXCL, holding the owner's pid. Two thane
// processes saving one id would replace each other's history on every
// step, so a session locked by another live process is never written:
// Resume continues it under a new id instead (see ForkedFrom).
//
// A lock whose process is gone (a crash, SIGKILL) is stale and is taken
// over, so a crash never leaves a session unresumable. Liveness is checked
// by pid on this machine only; a data directory shared between machines is
// not supported. When two processes take over the same stale lock at the
// same instant both may believe they hold it; that is accepted for an
// advisory lock that only guards against the user's own concurrent use.

// lockGrace is how long a lock file without a readable pid counts as held:
// the owner may be between creating the file and writing its pid.
const lockGrace = 10 * time.Second

func (r *Recorder) lockPath(id string) string { return filepath.Join(r.dir, id+".lock") }

// testHookAcquire, when set (tests only), runs at the start of acquire.
var testHookAcquire func(id string)

// acquire tries to take the lock of id for this process. held reports
// success; otherwise owner is the pid of the live process that holds it
// (0 when unknown). An error means the lock could not be checked.
// The caller holds r.mu.
func (r *Recorder) acquire(id string) (held bool, owner int, err error) {
	if testHookAcquire != nil {
		testHookAcquire(id)
	}
	if err := r.ensureDir(); err != nil {
		return false, 0, err
	}
	path := r.lockPath(id)
	me := os.Getpid()
	for attempt := 0; attempt < 3; attempt++ {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, werr := fmt.Fprintf(f, "%d\n", me)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				os.Remove(path)
				return false, 0, werr
			}
			return true, 0, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return false, 0, err
		}
		pid, age, err := readLock(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // released in the meantime
		case err != nil:
			return false, 0, err
		case pid == me:
			// Ours: another Recorder of this process, or a stale lock left
			// by an earlier process that had the same pid.
			return true, 0, nil
		case pid > 0 && processAlive(pid):
			return false, pid, nil
		case pid <= 0 && age < lockGrace:
			return false, 0, nil // being written by its owner
		}
		// Stale: its process is gone. Take it over.
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, 0, err
		}
	}
	return false, 0, fmt.Errorf("session: could not take the lock of %s", id)
}

// readLock returns the pid in a lock file (0 if it holds none) and the
// file's age. It refuses anything but a small regular file, so it never
// blocks on a FIFO.
func readLock(path string) (pid int, age time.Duration, err error) {
	st, err := os.Lstat(path)
	if err != nil {
		return 0, 0, err
	}
	if !st.Mode().IsRegular() {
		return 0, 0, fmt.Errorf("session: %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return 0, 0, err
	}
	// pids are 32-bit (pid_t, Windows DWORD): a larger number would be
	// truncated by kill(2)/OpenProcess, and one that becomes -1 probes
	// every process, so such a lock would never go stale. Treat it as
	// holding no pid (garbage).
	if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 0 && n <= math.MaxInt32 {
		pid = n
	}
	return pid, time.Since(st.ModTime()), nil
}

// release gives up the lock this Recorder holds, if any. The file is
// removed only while it still names this process, so a lock that another
// process took over is left alone. The caller holds r.mu.
func (r *Recorder) release() {
	if r.locked == "" {
		return
	}
	id := r.locked
	r.locked = ""
	r.unlock(id)
}

// unlock removes the lock file of id if it still names this process.
func (r *Recorder) unlock(id string) {
	path := r.lockPath(id)
	if pid, _, err := readLock(path); err == nil && pid == os.Getpid() {
		os.Remove(path)
	}
}

// lockCurrent makes sure this Recorder holds the lock of r.id before a
// save. If another live process holds it (rare: a lock that could not be
// checked at Resume, or a lock file removed by hand), the session is
// forked to a new id so the other process's file is never overwritten.
// If the lock cannot be checked at all, saving goes on without it.
// The caller holds r.mu.
func (r *Recorder) lockCurrent() {
	if r.locked == r.id {
		return
	}
	held, owner, err := r.acquire(r.id)
	if err == nil && !held {
		r.release()
		r.forkedFrom, r.forkOwner = r.id, owner
		r.id = r.newID()
		r.created = time.Time{}
		held, _, err = r.acquire(r.id)
	}
	if err == nil && held {
		r.release()
		r.locked = r.id
	}
}

// ForkedFrom reports whether the session was forked: the last Resume (or,
// rarely, a Save) found the session locked by another live thane process and
// continued it under a new id (CurrentID) with a copy of its history, so
// neither process overwrites the other. id is the original session and pid
// the process holding it (0 if unknown). Resume clears it.
func (r *Recorder) ForkedFrom() (id string, pid int, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.forkedFrom, r.forkOwner, r.forkedFrom != ""
}

// Close releases the session lock. Call it when the process is done with
// the Recorder; a later Save takes the lock again. A process that exits
// without Close leaves a stale lock, which the next owner takes over.
func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.release()
	return nil
}
