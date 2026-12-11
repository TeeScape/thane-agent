// Package session stores conversations on disk so they can be listed and
// resumed. Each session is one JSON file, <dir>/<id>.json, holding
// {"meta": …, "messages": […]}; files are 0600 in a 0700 directory and are
// replaced atomically (write a temp file, then rename). A process holds an
// advisory lock, <dir>/<id>.lock, on the session it writes (see lock.go).
package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
)

// fileVersion is written into every session file.
const fileVersion = 1

// meta describes a session file. It is written first in the file so List
// can read it without decoding the messages.
type meta struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	Workspace string    `json:"workspace"`
	Title     string    `json:"title"`
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
	Messages  int       `json:"messages"`
}

type sessionFile struct {
	Meta     meta          `json:"meta"`
	Messages []llm.Message `json:"messages"`
}

// Recorder saves the current session and finds earlier ones of the same
// workspace. It implements core.Sessions; Save is meant to be the agent's
// Config.Persist. Its methods are safe for concurrent use.
type Recorder struct {
	dir       string // absolute
	workspace string // absolute, symlinks resolved when possible
	current   func() (provider, model string)
	now       func() time.Time // tests replace it

	mu      sync.Mutex
	id      string
	title   string    // kept once set, so compaction does not rename the session
	created time.Time // zero until the first Save
	locked  string    // id whose lock this Recorder holds, "" for none
	// forkedFrom and forkOwner describe the last fork (see ForkedFrom).
	forkedFrom string
	forkOwner  int
}

var _ core.Sessions = (*Recorder)(nil)

// NewRecorder prepares a session store in dir for the given workspace root.
// current reports the provider and model recorded in each save; it may be
// nil. Nothing is written until the first Save with at least one message.
func NewRecorder(dir, workspace string, current func() (provider, model string)) (*Recorder, error) {
	if dir == "" {
		return nil, errors.New("session: no directory")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	ws, err := filepath.Abs(workspace)
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	if real, err := filepath.EvalSymlinks(ws); err == nil {
		ws = real
	}
	r := &Recorder{dir: absDir, workspace: filepath.Clean(ws), current: current, now: time.Now}
	r.id = r.newID()
	return r, nil
}

// newID returns a time-sortable id like 20261210-153045-ab12 that has no
// file yet.
func (r *Recorder) newID() string {
	var id string
	for i := 0; i < 10; i++ {
		var b [2]byte
		suffix := ""
		if _, err := rand.Read(b[:]); err == nil {
			suffix = hex.EncodeToString(b[:])
		} else { // practically never; the suffix only avoids collisions
			suffix = fmt.Sprintf("%04x", time.Now().UnixNano()&0xffff)
		}
		id = r.now().Format("20060102-150405") + "-" + suffix
		if _, err := os.Lstat(r.path(id)); errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return id
}

func (r *Recorder) path(id string) string { return filepath.Join(r.dir, id+".json") }

// CurrentID returns the id the next Save writes to.
func (r *Recorder) CurrentID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.id
}

// New starts a fresh session id (no file until its first Save) and
// releases the lock on the previous one.
func (r *Recorder) New() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.release()
	r.id = r.newID()
	r.title = ""
	r.created = time.Time{}
}

// Save writes h as the current session. An empty history writes nothing.
// The first Save of an id takes its lock.
func (r *Recorder) Save(h []llm.Message) error {
	if len(h) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lockCurrent() // may switch r.id (fork) if another process owns it
	now := r.now()
	if r.created.IsZero() {
		r.created = now
	}
	if r.title == "" {
		r.title = titleOf(h)
	}
	var provider, model string
	if r.current != nil {
		provider, model = r.current()
	}
	f := sessionFile{
		Meta: meta{
			Version: fileVersion, ID: r.id, Workspace: r.workspace, Title: r.title,
			Provider: provider, Model: model, Created: r.created, Updated: now, Messages: len(h),
		},
		Messages: h,
	}
	data, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return fmt.Errorf("session: encode: %w", err)
	}
	return r.writeAtomic(r.path(r.id), data)
}

// ensureDir creates the session directory 0700, tightening one that
// already existed with wider permissions.
func (r *Recorder) ensureDir() error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if st, err := os.Stat(r.dir); err == nil && st.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(r.dir, 0o700); err != nil {
			return fmt.Errorf("session: %w", err)
		}
	}
	return nil
}

// writeAtomic replaces path with data so that readers (and a crash) see
// either the old or the new content, never a partial file.
func (r *Recorder) writeAtomic(path string, data []byte) error {
	if err := r.ensureDir(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(r.dir, ".save-*.tmp") // created 0600
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("session: save: %w", err)
	}
	return nil
}

// List returns this workspace's sessions, newest first.
func (r *Recorder) List() ([]core.SessionInfo, error) {
	ms, err := r.metas()
	if err != nil {
		return nil, err
	}
	out := make([]core.SessionInfo, 0, len(ms))
	for _, m := range ms {
		out = append(out, core.SessionInfo{
			ID: m.ID, Title: m.Title, Provider: m.Provider, Model: m.Model,
			Updated: m.Updated, Messages: m.Messages,
		})
	}
	return out, nil
}

// Latest returns the id of this workspace's most recently updated session.
func (r *Recorder) Latest() (string, bool) {
	ms, err := r.metas()
	if err != nil || len(ms) == 0 {
		return "", false
	}
	return ms[0].ID, true
}

// Resume makes the session id (or the only session of this workspace whose
// id starts with it) current and returns its history. Later Saves update
// that file. If another live thane process holds the session's lock, the
// session is forked instead: the history is returned as usual, but the
// current id becomes a new one (written at the next Save) and ForkedFrom
// reports it. The lock on the previous session is released.
func (r *Recorder) Resume(id string) ([]llm.Message, error) {
	id = strings.TrimSpace(id)
	if !validID(id) {
		return nil, fmt.Errorf("session: invalid session id %q", id)
	}
	ms, err := r.metas()
	if err != nil {
		return nil, err
	}
	var matches []string
	for _, m := range ms {
		if m.ID == id {
			matches = []string{id}
			break
		}
		if strings.HasPrefix(m.ID, id) {
			matches = append(matches, m.ID)
		}
	}
	switch {
	case len(matches) == 0:
		return nil, fmt.Errorf("session: no session %q in this workspace", id)
	case len(matches) > 1:
		shown := matches
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return nil, fmt.Errorf("session: %q matches %d sessions (%s); give more of the id",
			id, len(matches), strings.Join(shown, ", "))
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	id = matches[0]
	// The lock is checked before the file is read. Read first, and the
	// owner could save its last turns and exit in between: this process
	// would then take over the lock with an older copy of the history, and
	// its next Save would erase those turns.
	forked, owner, newLock := false, 0, false
	if r.locked != id {
		held, o, err := r.acquire(id)
		switch {
		case err == nil && !held:
			forked, owner = true, o
		case err == nil:
			newLock = true
		}
		// err != nil: the lock could not be checked (e.g. an unreadable
		// lock file). Resume without one rather than refuse; Save tries
		// again.
	}
	data, err := os.ReadFile(r.path(id))
	var f sessionFile
	if err == nil {
		if uerr := json.Unmarshal(data, &f); uerr != nil {
			err = fmt.Errorf("session %s: %w", id, uerr)
		}
	} else {
		err = fmt.Errorf("session: %w", err)
	}
	if err != nil {
		if newLock {
			r.unlock(id) // nothing was resumed; keep the current session as it was
		}
		return nil, err
	}
	r.forkedFrom, r.forkOwner = "", 0
	switch {
	case forked:
		// Another live process owns it: continue in a new session so
		// neither overwrites the other's history.
		r.release()
		r.id = r.newID()
		r.title = f.Meta.Title
		r.created = time.Time{}
		r.forkedFrom, r.forkOwner = id, owner
		return f.Messages, nil
	case newLock:
		r.release()
		r.locked = id
	case r.locked != id:
		r.release() // resuming without a lock (see above)
	}
	r.id = id
	r.title = f.Meta.Title
	r.created = f.Meta.Created
	return f.Messages, nil
}

// metas reads the meta of every session file of this workspace, newest
// first. Unreadable or foreign files are skipped.
func (r *Recorder) metas() ([]meta, error) {
	entries, err := os.ReadDir(r.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	var out []meta
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validID(id) || !e.Type().IsRegular() {
			continue
		}
		m, err := readMeta(filepath.Join(r.dir, e.Name()))
		if err != nil || filepath.Clean(m.Workspace) != r.workspace {
			continue
		}
		m.ID = id // the file name is authoritative
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// readMeta decodes only the "meta" member of a session file, stopping
// before the (possibly large) message list.
func readMeta(path string) (meta, error) {
	f, err := os.Open(path)
	if err != nil {
		return meta{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return meta{}, errors.New("not a session file")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return meta{}, err
		}
		if key, _ := t.(string); key == "meta" {
			var m meta
			err := dec.Decode(&m)
			return m, err
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return meta{}, err
		}
	}
	return meta{}, errors.New("session file has no meta")
}

// validID accepts session ids and id prefixes: 1–64 ASCII letters, digits
// and dashes. Nothing else can reach a file path (no dots, no slashes).
func validID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// titleOf is the first user text of h on one line, at most 60 characters.
func titleOf(h []llm.Message) string {
	for _, m := range h {
		if m.Role != llm.RoleUser {
			continue
		}
		t := strings.Join(strings.Fields(m.Text()), " ")
		if t == "" {
			continue
		}
		if r := []rune(t); len(r) > 60 {
			t = string(r[:59]) + "…"
		}
		return t
	}
	return ""
}
