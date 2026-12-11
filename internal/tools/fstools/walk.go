package fstools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// skipNames are never entered or reported by list_dir, glob and grep
// (unless the path argument points inside them).
var skipNames = map[string]bool{
	".git": true, "node_modules": true, ".venv": true, "venv": true,
	"__pycache__": true, ".mypy_cache": true, ".pytest_cache": true,
	".next": true, ".cache": true, ".idea": true, ".DS_Store": true,
}

// walkLimit bounds the entries one walk visits, so a search started at a
// huge tree still finishes.
const walkLimit = 100000

// ignoreRule is one supported line of the workspace root .gitignore.
type ignoreRule struct {
	pattern  string // path.Match pattern
	anchored bool   // matched against the path relative to the root, not the name
	dirOnly  bool
}

// Limits on the root .gitignore. Parsing compares every rule with every
// "!" line, and every walked entry is matched against every rule, so a
// hostile .gitignore could otherwise stall list_dir, glob and grep for
// minutes. A .gitignore over any limit is not applied at all and the
// walkers say so: failing open shows more files, never hides files git
// would keep (which dropping only some "!" lines could do).
const (
	maxIgnoreFile      = 1 << 20  // bytes in the file
	maxIgnoreRules     = 1000     // ignore rules (lines other than "!" lines)
	maxIgnoreNegations = 100      // "!" lines
	maxIgnoreLine      = 256      // bytes in one pattern line
	maxIgnoreRuleBytes = 16 << 10 // bytes of all ignore patterns together
	// maxIgnoreExceptWork bounds the rule-versus-"!" comparison: the total
	// bytes of the rules times the total bytes of the "!" patterns, which
	// bounds the work path.Match does over all pairs (a few tenths of a
	// second for crafted patterns; ordinary files are far below it).
	maxIgnoreExceptWork = 8 << 20
)

// One list_dir, glob or grep call may spend ignoreMatchBudget plus
// ignoreMatchPerEntry for every entry it checked matching entries against
// the .gitignore rules. Ordinary rules cost a fraction of a microsecond
// each, so even maxIgnoreRules of them stay under the per-entry allowance
// and never trip this. But path.Match's cost grows with pattern length
// times name length, and crafted patterns and file names within the limits
// above can make one entry take a tenth of a second. Past the budget the
// rules are dropped for the rest of the call (fail open), with a note.
// Variables so tests can lower them.
var (
	ignoreMatchBudget   = time.Second
	ignoreMatchPerEntry = 500 * time.Microsecond
)

// ignoreCache keeps the parsed root .gitignore so that it is not parsed
// again on every call while it is unchanged (same file, size and mtime).
type ignoreCache struct {
	mu    sync.Mutex
	fi    fs.FileInfo // version the rules came from; nil = nothing cached
	rules []ignoreRule
	note  string
}

// load returns the rules of <root>/.gitignore, and a note when the file
// was not applied. The error is only ever ctx's.
func (c *ignoreCache) load(ctx context.Context, root string) ([]ignoreRule, string, error) {
	file := filepath.Join(root, ".gitignore")
	cur, err := os.Lstat(file)
	if err != nil {
		return nil, "", nil // no .gitignore: no rules
	}
	c.mu.Lock()
	if c.fi != nil && sameVersion(c.fi, cur) {
		rules, note := c.rules, c.note
		c.mu.Unlock()
		return rules, note, nil
	}
	c.mu.Unlock()
	rules, fi, note, err := loadIgnore(ctx, file)
	if err != nil {
		return nil, "", err
	}
	if fi != nil {
		c.mu.Lock()
		c.fi, c.rules, c.note = fi, rules, note
		c.mu.Unlock()
	}
	return rules, note, nil
}

// sameVersion reports whether a and b describe the same file, unchanged.
func sameVersion(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// loadIgnore reads and parses the .gitignore at file. A missing or
// unreadable file (or a symlink, FIFO, ...) means no rules and a nil fi
// (nothing to cache). The error is only ever ctx's.
func loadIgnore(ctx context.Context, file string) (rules []ignoreRule, fi fs.FileInfo, note string, err error) {
	f, fi, err := openRegular(file, ".gitignore")
	if err != nil {
		return nil, nil, "", nil
	}
	defer f.Close()
	if fi.Size() > maxIgnoreFile {
		return nil, fi, ignoreNote("it is larger than " + humanSize(maxIgnoreFile)), nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIgnoreFile+1))
	if err != nil || int64(len(data)) > maxIgnoreFile {
		return nil, nil, "", nil // unreadable, or grew while being read
	}
	rules, note, err = parseIgnore(ctx, string(data))
	if err != nil {
		return nil, nil, "", err
	}
	return rules, fi, note, nil
}

// ignoreNote is the note shown when the root .gitignore is not applied.
func ignoreNote(why string) string {
	return "the root .gitignore was not applied because " + why + "; files it ignores may be listed"
}

// parseIgnore parses the simple patterns of a .gitignore: names and globs
// ("build", "*.log"), directory-only patterns ("dist/") and anchored ones
// ("/out", "docs/gen"); a leading "**/" is accepted. Other uses of "**" are
// skipped. Negation ("!x") is not supported; instead, any rule a "!" line
// makes an exception to is dropped, so the rules never hide files git
// would keep (e.g. "*" followed by "!*.go"). Over the limits above it
// returns no rules and a note. The error is only ever ctx's.
func parseIgnore(ctx context.Context, text string) ([]ignoreRule, string, error) {
	var rules []ignoreRule
	var negated []string // the patterns of "!" lines
	ruleBytes, negBytes := 0, 0
	for i, line := range strings.Split(text, "\n") {
		if i%1024 == 0 && ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		line = strings.TrimRight(line, " \t\r")
		if line == "" || line[0] == '#' {
			continue
		}
		if len(line) > maxIgnoreLine {
			return nil, ignoreNote(fmt.Sprintf("a line is longer than %d bytes", maxIgnoreLine)), nil
		}
		if line[0] == '!' {
			if len(negated) == maxIgnoreNegations {
				return nil, ignoreNote(fmt.Sprintf("it has more than %d \"!\" lines", maxIgnoreNegations)), nil
			}
			n := strings.Trim(strings.TrimPrefix(line[1:], "**/"), "/")
			negated = append(negated, n)
			negBytes += len(n)
			continue
		}
		var r ignoreRule
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		anyDepth := strings.HasPrefix(line, "**/")
		if anyDepth {
			line = line[3:]
		}
		if strings.Contains(line, "**") || (anyDepth && strings.Contains(line, "/")) {
			continue
		}
		if !anyDepth && strings.Contains(line, "/") {
			r.anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		if line == "" {
			continue
		}
		if _, err := path.Match(line, ""); err != nil {
			continue // malformed pattern
		}
		if len(rules) == maxIgnoreRules {
			return nil, ignoreNote(fmt.Sprintf("it has more than %d rules", maxIgnoreRules)), nil
		}
		r.pattern = line
		rules = append(rules, r)
		ruleBytes += len(line)
	}
	if ruleBytes > maxIgnoreRuleBytes {
		return nil, ignoreNote("its patterns are too long in total"), nil
	}
	if len(negated) > 0 && ruleBytes*negBytes > maxIgnoreExceptWork {
		return nil, ignoreNote("it combines too many rules with \"!\" lines"), nil
	}
	kept := rules[:0]
	for _, r := range rules {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if !r.excepted(negated) {
			kept = append(kept, r)
		}
	}
	return kept, "", nil
}

// excepted reports whether one of the negated patterns, read as a plain
// name or path, is matched by r: then git would keep some files r covers.
func (r ignoreRule) excepted(negated []string) bool {
	for _, n := range negated {
		subject := path.Base(n)
		if r.anchored {
			subject = n
		}
		if ok, _ := path.Match(r.pattern, subject); ok {
			return true
		}
	}
	return false
}

// filter applies the ignore rules: skipNames plus the root .gitignore.
// One filter serves one call and is not safe for concurrent use.
type filter struct {
	wsRoot string
	rules  []ignoreRule  // shared with the cache: read only
	note   string        // set when the root .gitignore was not (fully) applied
	spent  time.Duration // matching time so far (see ignoreMatchBudget)
	checks int           // entries matched so far
}

// newFilter loads the ignore rules. The error is only ever ctx's.
func (s *state) newFilter(ctx context.Context) (*filter, error) {
	rules, note, err := s.ignore.load(ctx, s.ws.Root)
	if err != nil {
		return nil, err
	}
	return &filter{wsRoot: s.ws.Root, rules: rules, note: note}, nil
}

// addNote appends the filter's note, if any, to notes.
func (f *filter) addNote(notes []string) []string {
	if f.note != "" {
		notes = append(notes, f.note)
	}
	return notes
}

// ignored reports whether the entry at abs (named name) is skipped.
func (f *filter) ignored(abs, name string, isDir bool) bool {
	return skipNames[name] || f.gitignored(abs, isDir)
}

// gitignored applies the root .gitignore to entries inside the root.
func (f *filter) gitignored(abs string, isDir bool) bool {
	if len(f.rules) == 0 {
		return false
	}
	rel, err := filepath.Rel(f.wsRoot, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false // outside the root (an extra directory)
	}
	rel = filepath.ToSlash(rel)
	name := path.Base(rel)
	start := time.Now()
	defer func() {
		f.spent += time.Since(start)
		f.checks++
		if f.spent > ignoreMatchBudget+time.Duration(f.checks)*ignoreMatchPerEntry {
			f.rules = nil
			f.note = "the root .gitignore was not applied to all entries because matching its rules took too long; files it ignores may be listed"
		}
	}()
	for _, r := range f.rules {
		if r.dirOnly && !isDir {
			continue
		}
		subject := name
		if r.anchored {
			subject = rel
		}
		if ok, _ := path.Match(r.pattern, subject); ok {
			return true
		}
	}
	return false
}

// sensitiveRel reports whether an entry found under a base directory looks
// like a secret. rel is slash-separated and relative to the base the call
// named: naming a sensitive directory (a Sensitive call the user approves)
// shows its ordinary files, while files that look like secrets stay hidden.
func sensitiveRel(rel string) bool { return isSensitive("/" + rel) }

// hideEntry reports whether a walked or listed entry is left out as a
// possible secret. abs is its absolute path, rel its path relative to the
// base, and baseSensitive whether the base's own absolute path looks like a
// secret. The relative check alone misses patterns that straddle the base
// (walking ".config" finds "gcloud/...", which only matches
// "/.config/gcloud/" as a whole; walking ".git" finds "config") and the
// directories registered with tools.AddSensitiveDir, which only match
// absolute paths. The absolute check is skipped when the base itself looks
// like a secret: then every path below it matches, and listing an approved
// directory such as .ssh would show nothing.
func hideEntry(baseSensitive bool, abs, rel string) bool {
	return sensitiveRel(rel) || (!baseSensitive && isSensitive(abs))
}

// errStop ends a walk early without an error.
var errStop = errors.New("stop walk")

// walk calls fn for every entry below base (a real directory) in lexical
// order, with rel slash-separated and relative to base. It never follows
// symlinks: a symlinked directory is passed to fn as a non-directory entry
// and never entered. Ignored entries are left out silently (directories are
// not entered). Entries that look like secrets are not passed to fn nor
// entered (see hideEntry); they go to hidden (may be nil) so the caller
// can count the ones that matter to it. fn may return filepath.SkipDir for
// a directory, or errStop. truncated reports that walkLimit was reached.
func walk(ctx context.Context, base string, f *filter,
	fn func(abs, rel string, d fs.DirEntry) error,
	hidden func(rel string, isDir bool),
) (truncated bool, err error) {
	visited := 0
	baseSensitive := isSensitive(base)
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == base {
				return err
			}
			return nil // unreadable entry: leave it out and go on
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p == base {
			return nil
		}
		visited++
		if visited > walkLimit {
			truncated = true
			return errStop
		}
		r, err := filepath.Rel(base, p)
		if err != nil {
			return nil
		}
		rel, isDir := filepath.ToSlash(r), d.IsDir()
		skip := f.ignored(p, d.Name(), isDir)
		if !skip && hideEntry(baseSensitive, p, rel) {
			skip = true
			if hidden != nil {
				hidden(rel, isDir)
			}
		}
		if skip {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		return fn(p, rel, d)
	})
	if errors.Is(err, errStop) {
		err = nil
	}
	return truncated, err
}

// globPat is a slash-separated glob split into segments. A "**" segment
// matches any number of whole segments (including none); other segments
// use path.Match, so "*" and "?" never cross a "/".
type globPat []string

// compileGlob validates a relative glob and splits it into segments.
func compileGlob(p string) (globPat, error) {
	p = path.Clean(filepath.ToSlash(strings.TrimSpace(p)))
	if p == "." || p == "" {
		return nil, errors.New("empty pattern")
	}
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return nil, errors.New("pattern must be relative; use the path argument to choose the directory")
	}
	segs := strings.Split(p, "/")
	for _, s := range segs {
		if s == ".." {
			return nil, errors.New(`pattern must not contain ".."; use the path argument to choose the directory`)
		}
		if s == "**" {
			continue
		}
		if _, err := path.Match(s, ""); err != nil {
			return nil, errors.New("malformed pattern " + p)
		}
	}
	return segs, nil
}

// states runs the pattern over the path segments and returns which pattern
// positions are reachable; position len(g) means "matched completely".
func (g globPat) states(segs []string) []bool {
	cur := make([]bool, len(g)+1)
	cur[0] = true
	g.closure(cur)
	for _, seg := range segs {
		next := make([]bool, len(g)+1)
		for i := 0; i < len(g); i++ {
			if !cur[i] {
				continue
			}
			if g[i] == "**" {
				next[i] = true // ** takes this segment and may take more
			} else if ok, _ := path.Match(g[i], seg); ok {
				next[i+1] = true
			}
		}
		g.closure(next)
		cur = next
	}
	return cur
}

// closure lets every "**" also match zero segments.
func (g globPat) closure(s []bool) {
	for i := 0; i < len(g); i++ {
		if s[i] && g[i] == "**" {
			s[i+1] = true
		}
	}
}

func (g globPat) match(segs []string) bool { return g.states(segs)[len(g)] }

// canDescend reports whether a path below the directory segs could match.
func (g globPat) canDescend(segs []string) bool {
	st := g.states(segs)
	for i := 0; i < len(g); i++ {
		if st[i] {
			return true
		}
	}
	return false
}

// expandBraces expands "{a,b}" alternatives (not nested), e.g.
// "*.{ts,tsx}" -> ["*.ts", "*.tsx"]. At most 64 results.
func expandBraces(p string) []string {
	out := []string{p}
	for {
		var next []string
		changed := false
		for _, s := range out {
			open := strings.IndexByte(s, '{')
			end := -1
			if open >= 0 {
				end = strings.IndexByte(s[open:], '}')
			}
			if open < 0 || end < 0 {
				next = append(next, s)
				continue
			}
			end += open
			changed = true
			for _, alt := range strings.Split(s[open+1:end], ",") {
				next = append(next, s[:open]+alt+s[end+1:])
			}
		}
		if !changed || len(next) > 64 {
			return out
		}
		out = next
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
