package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// state remembers, per job, when each file was last looked at, so per-file
// jobs spread a project over several runs and skip unchanged files.
type state struct {
	Files map[string]look `json:"files"`
}

// look records one look at a file: the file's modification time then (so
// a later change is noticed whatever the clocks say) and when it was.
type look struct {
	MTime  int64 `json:"mtime"`  // unix nanoseconds
	Looked int64 `json:"looked"` // unix seconds
}

func statePath(reportDir, job string) string {
	return filepath.Join(reportDir, ".state", job+".json")
}

func loadState(reportDir, job string) *state {
	st := &state{Files: map[string]look{}}
	data, err := os.ReadFile(statePath(reportDir, job))
	if err != nil {
		return st
	}
	if json.Unmarshal(data, st) != nil || st.Files == nil {
		return &state{Files: map[string]look{}}
	}
	return st
}

func (st *state) save(reportDir, job string) error {
	p := statePath(reportDir, job)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// candidate is a file with its modification time.
type candidate struct {
	path  string
	mtime time.Time
}

// mark records a look at path with modification time mtime.
func (st *state) mark(path string, mtime time.Time, now time.Time) {
	st.Files[path] = look{MTime: mtime.UnixNano(), Looked: now.Unix()}
}

// pick chooses up to max files to look at: new or changed files first (in
// path order), then, when revisit > 0, files whose last look is older than
// revisit (oldest look first). Files deleted since are dropped from st.
func (st *state) pick(files []candidate, max int, now time.Time, revisit time.Duration) []string {
	present := make(map[string]bool, len(files))
	var fresh, old []candidate
	for _, f := range files {
		present[f.path] = true
		last, seen := st.Files[f.path]
		switch {
		case !seen || f.mtime.UnixNano() != last.MTime:
			fresh = append(fresh, f)
		case revisit > 0 && now.Sub(time.Unix(last.Looked, 0)) >= revisit:
			old = append(old, f)
		}
	}
	for p := range st.Files {
		if !present[p] {
			delete(st.Files, p)
		}
	}
	sort.SliceStable(old, func(a, b int) bool {
		return st.Files[old[a].path].Looked < st.Files[old[b].path].Looked
	})
	var out []string
	for _, f := range append(fresh, old...) {
		if len(out) == max {
			break
		}
		out = append(out, f.path)
	}
	return out
}
