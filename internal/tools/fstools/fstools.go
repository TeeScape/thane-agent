// Package fstools implements the file tools offered to the model —
// read_file, write_file, edit_file, list_dir, glob and grep — plus the line
// diff used in approval previews.
//
// Security rules applied throughout:
//   - every path argument goes through Workspace.Resolve, which resolves
//     symlinks and refuses anything outside the workspace;
//   - only regular files are read or replaced (never FIFOs, devices, ...);
//   - walkers never follow symlinks, never read through symlinked files, and
//     skip files that look like secrets unless the call names them directly
//     (such a call is marked Sensitive, so the user is always asked);
//   - the secret check is caseless (tools.FoldName) and is applied to the
//     path as given and to the resolved absolute path (and in walks to the
//     absolute path as well as the walk-relative one);
//   - opens never wait on a FIFO, and the root .gitignore is bounded so a
//     hostile one cannot stall the walkers;
//   - overwriting or editing a file requires that thane read it earlier in the
//     session and that its size and mtime have not changed since;
//   - Preview never changes anything on disk.
package fstools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// New returns the file tools bound to ws, in the documented order:
// read_file, write_file, edit_file, list_dir, glob, grep. They share one
// read tracker.
func New(ws *tools.Workspace) []tools.Tool {
	s := &state{ws: ws, files: tracker{seen: map[string]stamp{}}}
	return []tools.Tool{
		&readFile{s},
		&writeFile{s},
		&editFile{s},
		&listDir{s},
		&globTool{s},
		&grepTool{s},
	}
}

// state is shared by all tools returned from one New call.
type state struct {
	ws     *tools.Workspace
	files  tracker
	ignore ignoreCache // parsed root .gitignore
}

// stamp identifies one version of a file by size and modification time.
type stamp struct {
	size  int64
	mtime time.Time
}

// tracker remembers, per real path, the file version thane last read or wrote.
type tracker struct {
	mu   sync.Mutex
	seen map[string]stamp
}

func (t *tracker) record(path string, fi fs.FileInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen[path] = stamp{size: fi.Size(), mtime: fi.ModTime()}
}

// checkFresh returns an error unless thane read (or wrote) path in this
// session and fi, its current info, still matches that version.
func (t *tracker) checkFresh(path, shown string, fi fs.FileInfo) error {
	t.mu.Lock()
	st, ok := t.seen[path]
	t.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s already exists and has not been read in this session; call read_file on it first", shown)
	}
	if st.size != fi.Size() || !st.mtime.Equal(fi.ModTime()) {
		return fmt.Errorf("%s has changed since it was last read (edited by the user or another program); call read_file again before changing it", shown)
	}
	return nil
}

// target is a resolved path argument.
type target struct {
	abs       string // real absolute path inside the workspace
	shown     string // as shown to the user and the model: relative to the root when inside it
	sensitive bool   // looks like a secret (by the given or the resolved name)
}

// resolve confines a model-supplied path to the workspace.
func (s *state) resolve(p string) (target, error) {
	if s.ws == nil {
		return target{}, errors.New("no workspace configured")
	}
	abs, err := s.ws.Resolve(p)
	if err != nil {
		return target{}, err
	}
	// Check both names: a link called "notes" pointing at ".env" and a
	// link called ".env" pointing elsewhere are both treated as secrets.
	// The absolute path also catches directories registered with
	// tools.AddSensitiveDir (thane's own config and data).
	sensitive := isSensitive(p) || isSensitive(abs)
	if !sensitive && !s.isWorkspaceDir(abs) {
		sensitive = storedNameSensitive(abs)
	}
	return target{abs: abs, shown: s.ws.Rel(abs), sensitive: sensitive}, nil
}

// isSensitive is the secret check of all file tools. tools.IsSensitive is
// caseless (tools.FoldName): on case-insensitive file systems (the macOS
// and Windows defaults) ".AWS/credentials" and "id_rſa" (U+017F) open the
// same file as ".aws/credentials" and "id_rsa". Directories registered
// with tools.AddSensitiveDir only match absolute paths, so callers check
// the absolute path as well as the one the model gave or a walk-relative
// one.
//
// Default APFS uses full case folding, where one rune can stand for
// several letters: ".ßh/config" opens .ssh/config, ".conﬁg/gh/hosts.yml"
// (U+FB01) opens .config/gh/hosts.yml and "x.tfﬆate" opens x.tfstate.
// tools.FoldName now spells those runes out itself; the path is still also
// checked with them expanded here (expandFolds), as a second guard.
func isSensitive(p string) bool {
	if tools.IsSensitive(p) {
		return true
	}
	if q := expandFolds(p); q != p {
		return tools.IsSensitive(q)
	}
	return false
}

// multiFolds are the runes that APFS case folding turns into two or three
// ASCII letters; probed on macOS, they are the only ones besides U+017F and
// U+212A (which tools.FoldName handles) that alias an ASCII name.
var multiFolds = strings.NewReplacer(
	"ß", "ss", "ẞ", "ss", // U+00DF, U+1E9E
	"ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl", "ﬃ", "ffi", "ﬄ", "ffl", // U+FB00-FB04
	"ﬅ", "st", "ﬆ", "st", // U+FB05, U+FB06
)

// expandFolds spells out the runes in multiFolds; ASCII paths (nearly all)
// are returned as they are without scanning them twice.
func expandFolds(p string) string {
	for i := 0; i < len(p); i++ {
		if p[i] >= 0x80 {
			return multiFolds.Replace(p)
		}
	}
	return p
}

// isWorkspaceDir reports whether abs is the root or an extra directory.
func (s *state) isWorkspaceDir(abs string) bool {
	if abs == s.ws.Root {
		return true
	}
	for _, e := range s.ws.Extra {
		if abs == e {
			return true
		}
	}
	return false
}

// storedNameSensitive reports whether the existing entry at abs is also
// stored in its directory under a name that looks like a secret, although
// the spelling used to reach it does not. This is defence in depth for
// file systems that match names loosely (case- and normalization-
// insensitive APFS opens several spellings as one file; FoldName covers
// the ones known to reach secret names): the directory is listed and each
// secret-looking entry is compared with os.SameFile, which also catches a
// hard link to a secret under an innocent name next to it. Any error means
// "no"; the name checks above still apply.
func storedNameSensitive(abs string) bool {
	li, err := os.Lstat(abs)
	if err != nil {
		return false // does not exist yet (a new file)
	}
	dir := filepath.Dir(abs)
	names, err := readDirNames(dir)
	if err != nil {
		return false
	}
	for _, n := range names {
		p := filepath.Join(dir, n)
		if !isSensitive(p) {
			continue
		}
		if fi, err := os.Lstat(p); err == nil && os.SameFile(li, fi) {
			return true
		}
	}
	return false
}

var errNotDir = errors.New("not a directory")

// openDir opens a directory for reading without blocking on a FIFO
// swapped in for it (see openNoBlock).
func openDir(dir string) (*os.File, error) {
	f, err := openNoBlock(dir)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.IsDir() {
		f.Close()
		return nil, &fs.PathError{Op: "open", Path: dir, Err: errNotDir}
	}
	return f, nil
}

// readDirNames lists the names in dir, unsorted.
func readDirNames(dir string) ([]string, error) {
	f, err := openDir(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// readDir is os.ReadDir (entries sorted by name) without blocking on a
// FIFO swapped in for the directory.
func readDir(dir string) ([]fs.DirEntry, error) {
	f, err := openDir(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, err
}

// fileErr turns a filesystem error into a short message naming the path as
// shown to the model.
func fileErr(err error, shown string) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s does not exist", shown)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("permission denied: %s", shown)
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %v", shown, pe.Err)
	}
	return fmt.Errorf("%s: %v", shown, err)
}

// kindErr returns nil for a regular file and an explanatory error otherwise.
func kindErr(fi fs.FileInfo, shown string) error {
	m := fi.Mode()
	switch {
	case m.IsRegular():
		return nil
	case m.IsDir():
		return fmt.Errorf("%s is a directory; use list_dir or glob to see its contents", shown)
	case m&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link", shown)
	}
	return fmt.Errorf("%s is not a regular file", shown)
}

// openRegular opens path for reading. It first checks, without following a
// final symlink, that path is a regular file (opening a FIFO would block
// forever), then verifies the opened file is the one it checked, so a file
// swapped in between is refused. The open itself does not block either
// (openNoBlock), so a FIFO swapped in between cannot hang the call before
// that second check.
func openRegular(path, shown string) (*os.File, fs.FileInfo, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fileErr(err, shown)
	}
	if err := kindErr(li, shown); err != nil {
		return nil, nil, err
	}
	f, err := openNoBlock(path)
	if err != nil {
		return nil, nil, fileErr(err, shown)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, fileErr(err, shown)
	}
	if !os.SameFile(li, fi) {
		f.Close()
		return nil, nil, fmt.Errorf("%s changed while it was being opened; try again", shown)
	}
	return f, fi, nil
}

// readCapped reads a whole regular file, refusing files over max bytes.
func readCapped(path, shown string, max int64) ([]byte, fs.FileInfo, error) {
	f, fi, err := openRegular(path, shown)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if fi.Size() > max {
		return nil, nil, fmt.Errorf("%s is too large (%s; limit %s)", shown, humanSize(fi.Size()), humanSize(max))
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, fileErr(err, shown)
	}
	if int64(len(data)) > max {
		return nil, nil, fmt.Errorf("%s grew while it was being read; try again", shown)
	}
	return data, fi, nil
}

// binarySniff is how much of a file is checked for NUL bytes.
const binarySniff = 8 << 10

// isBinary reports whether data (the start of a file) contains a NUL byte
// in its first 8 KiB.
func isBinary(data []byte) bool {
	if len(data) > binarySniff {
		data = data[:binarySniff]
	}
	for _, c := range data {
		if c == 0 {
			return true
		}
	}
	return false
}

// isCRLF reports whether s has line breaks and every one of them is \r\n.
func isCRLF(s string) bool {
	n := strings.Count(s, "\n")
	return n > 0 && strings.Count(s, "\r\n") == n
}

func toLF(s string) string   { return strings.ReplaceAll(s, "\r\n", "\n") }
func toCRLF(s string) string { return strings.ReplaceAll(toLF(s), "\n", "\r\n") }

// writeAtomic replaces path with data. It writes a temporary file in the
// same directory, gives it mode, syncs it and renames it over path, so a
// crash never leaves a half-written file and a symlink planted at path in
// the meantime is replaced rather than followed.
func writeAtomic(path string, data []byte, mode fs.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".thane-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	// Chmod sets the exact mode (CreateTemp uses 0600, the umask is not applied).
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// cutRunes keeps the first n runes of s; cut reports whether s was longer.
func cutRunes(s string, n int) (string, bool) {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos], true
		}
		i++
	}
	return s, false
}

// safeText makes s safe to print in the approval prompt: control characters
// other than newline and tab, and Unicode bidi controls, are shown as
// escapes, so file content cannot move the cursor, recolour the terminal or
// visually reorder the text the user is approving.
func safeText(s string) string {
	var b strings.Builder
	for _, r := range s { // invalid UTF-8 bytes arrive as U+FFFD
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", r)
		case r >= 0x80 && r < 0xa0, // C1 controls
			r == 0x061c, r == 0x200e, r == 0x200f, // bidi marks
			r >= 0x202a && r <= 0x202e, // bidi embeddings/overrides
			r >= 0x2066 && r <= 0x2069: // bidi isolates
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// safeLine is safeText for one-line summaries: newlines and tabs are
// escaped too and the result is cut to max runes.
func safeLine(s string, max int) string {
	s = strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(s)
	s, cut := cutRunes(safeText(s), max)
	if cut {
		s += "…"
	}
	return s
}

// humanSize formats a byte count, e.g. "512 B" or "1.5 KiB".
func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f := float64(n)
	for _, unit := range []string{"KiB", "MiB", "GiB"} {
		f /= 1024
		if f < 1024 || unit == "GiB" {
			return fmt.Sprintf("%.1f %s", f, unit)
		}
	}
	return "" // unreachable
}

// guardRun turns an unexpected panic into an error result so one bad call
// can never take the session down. The tools are written not to panic;
// this is only a last line of defence. It must be deferred directly.
func guardRun(name string, res *tools.Result) {
	if p := recover(); p != nil {
		*res = tools.Errorf("internal error in %s: %v", name, p)
	}
}

// guardPreview is guardRun for Preview.
func guardPreview(name string, err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("internal error in %s: %v", name, p)
	}
}

// cancelled is the result for a call whose context ended.
func cancelled(ctx context.Context) tools.Result {
	return tools.Errorf("cancelled: %v", ctx.Err())
}
