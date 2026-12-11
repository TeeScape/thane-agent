package lineedit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxHistory is how many entries are kept, in memory and on disk.
const maxHistory = 1000

// history is the list of submitted lines, oldest first. When path is set
// it is saved after every new entry: one JSON string per line, so entries
// that contain newlines survive. The file is written with mode 0600 in a
// directory created 0700.
type history struct {
	path    string // "" = not persisted
	entries []string
}

// loadHistory reads the history file. A missing file is an empty history;
// lines that are not JSON strings are skipped.
func loadHistory(path string) (*history, error) {
	h := &history{path: path}
	if path == "" {
		return h, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lineedit: reading history: %w", err)
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		var s string
		if len(line) > 0 && json.Unmarshal(line, &s) == nil && s != "" {
			h.entries = append(h.entries, s)
		}
	}
	if n := len(h.entries); n > maxHistory {
		h.entries = h.entries[n-maxHistory:]
	}
	// Tighten a file that others can read; it is rewritten 0600 anyway on
	// the next save.
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(path, 0o600)
	}
	return h, nil
}

// add records a submitted line. Blank lines, repeats of the previous entry
// and lines starting with a space (the shell's "ignorespace" convention for
// keeping something out of history) are not recorded. Saving errors are
// ignored: losing history must not break input.
func (h *history) add(line string) {
	if strings.TrimSpace(line) == "" || strings.HasPrefix(line, " ") {
		return
	}
	if n := len(h.entries); n > 0 && h.entries[n-1] == line {
		return
	}
	h.entries = append(h.entries, line)
	if n := len(h.entries); n > maxHistory {
		h.entries = append([]string(nil), h.entries[n-maxHistory:]...)
	}
	if h.path != "" {
		_ = h.save()
	}
}

// save writes the whole history atomically (temporary file + rename).
func (h *history) save() error {
	dir := filepath.Dir(h.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, e := range h.entries {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(dir, ".history-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), h.path)
}
