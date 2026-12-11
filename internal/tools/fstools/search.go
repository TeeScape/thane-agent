package fstools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	maxListEntries    = 500
	maxGlobResults    = 500
	defaultGrepMax    = 200
	maxGrepMax        = 1000
	grepLineRunes     = 300
	maxGrepFileBytes  = 10 << 20 // larger files are skipped by grep
	maxPatternRunes   = 1000     // longest glob/regex accepted
	summaryPathRunes  = 200
	summaryQueryRunes = 100
)

// resolveDir resolves an optional directory argument ("" = workspace root).
func (s *state) resolveDir(p string) (target, error) {
	if strings.TrimSpace(p) == "" {
		p = "."
	}
	tg, err := s.resolve(p)
	if err != nil {
		return tg, err
	}
	fi, err := os.Lstat(tg.abs)
	if err != nil {
		return tg, fileErr(err, tg.shown)
	}
	if !fi.IsDir() {
		return tg, fmt.Errorf("%s is not a directory", tg.shown)
	}
	return tg, nil
}

// readPreview is the preview shared by the read-only search tools.
func readPreview(summary string, tg target) tools.Preview {
	if tg.sensitive {
		summary = "SECRETS: " + summary
	}
	return tools.Preview{Risk: tools.RiskRead, Summary: summary, Sensitive: tg.sensitive}
}

// finish appends notes ("[...]" lines) to out.
func finish(out *strings.Builder, notes []string) string {
	for _, n := range notes {
		out.WriteString("[" + n + "]\n")
	}
	return out.String()
}

func hiddenNote(n int) string {
	return plural(n, "entry", "entries") + " that may hold secrets not shown; name such a file directly as the path to use it (the user will be asked)"
}

// ---- list_dir ----

type listDir struct{ s *state }

type listInput struct {
	Path string `json:"path"`
}

func (t *listDir) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "list_dir",
		Description: "List a directory (default: the workspace root). Entries are sorted by name; directories end with \"/\", " +
			"symbolic links with \"@\", files show their size. Skips .git, node_modules and similar, entries ignored by the root " +
			".gitignore, and files that may hold secrets. At most 500 entries.",
		Parameters: tools.Schema(map[string]any{
			"path": map[string]any{"type": "string", "description": "Directory path, relative to the workspace root or absolute (default: the root)."},
		}),
	}
}

func (t *listDir) parse(input json.RawMessage) (target, error) {
	var in listInput
	if err := tools.Decode(input, &in); err != nil {
		return target{}, err
	}
	return t.s.resolveDir(in.Path)
}

func (t *listDir) Preview(ctx context.Context, input json.RawMessage) (p tools.Preview, err error) {
	defer guardPreview("list_dir", &err)
	tg, err := t.parse(input)
	if err != nil {
		return p, err
	}
	return readPreview("list "+safeLine(tg.shown, summaryPathRunes), tg), nil
}

func (t *listDir) Run(ctx context.Context, input json.RawMessage) (res tools.Result) {
	defer guardRun("list_dir", &res)
	tg, err := t.parse(input)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	entries, err := readDir(tg.abs) // sorted by name
	if err != nil {
		return tools.Errorf("%v", fileErr(err, tg.shown))
	}
	f, err := t.s.newFilter(ctx)
	if err != nil {
		return cancelled(ctx)
	}
	baseSensitive := isSensitive(tg.abs)
	var out strings.Builder
	total, listed, ignored, hidden := 0, 0, 0, 0
	for _, e := range entries {
		if ctx.Err() != nil {
			return cancelled(ctx)
		}
		name := e.Name()
		abs := filepath.Join(tg.abs, name)
		switch {
		case f.ignored(abs, name, e.IsDir()):
			ignored++
			continue
		case hideEntry(baseSensitive, abs, name):
			hidden++
			continue
		}
		total++
		if listed == maxListEntries || out.Len() > outputBudget {
			continue // keep counting
		}
		listed++
		out.WriteString(formatEntry(e))
	}
	var notes []string
	if total == 0 {
		out.WriteString("(no entries)\n")
	}
	if listed < total {
		notes = append(notes, fmt.Sprintf("showing %d of %d entries; list a subdirectory or use glob to narrow down", listed, total))
	}
	if ignored > 0 {
		notes = append(notes, plural(ignored, "entry", "entries")+" skipped by ignore rules (.git, node_modules, .gitignore, ...); name one as the path to list it")
	}
	if hidden > 0 {
		notes = append(notes, hiddenNote(hidden))
	}
	notes = f.addNote(notes)
	return tools.Result{Output: finish(&out, notes)}
}

// formatEntry renders one list_dir line.
func formatEntry(e fs.DirEntry) string {
	name := safeLine(e.Name(), 1000)
	typ := e.Type()
	switch {
	case typ.IsDir():
		return name + "/\n"
	case typ&fs.ModeSymlink != 0:
		return name + "@\n"
	case typ.IsRegular():
		if info, err := e.Info(); err == nil {
			return fmt.Sprintf("%s  (%s)\n", name, humanSize(info.Size()))
		}
		return name + "\n"
	}
	return name + "  (special file)\n"
}

// ---- glob ----

type globTool struct{ s *state }

type globInput struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

func (t *globTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "glob",
		Description: "Find files whose path matches a glob pattern, relative to path (default: the workspace root). " +
			"\"*\" and \"?\" match within one path segment, \"**\" matches any number of directories, {a,b} gives alternatives: " +
			"e.g. \"**/*.go\", \"src/**/*.{ts,tsx}\", \"*.md\" (top level only). Results are relative to the workspace root, sorted, at most 500. " +
			"Skips .git, node_modules and similar, entries ignored by the root .gitignore, and files that may hold secrets; symbolic links to directories are not followed.",
		Parameters: tools.Schema(map[string]any{
			"pattern": map[string]any{"type": "string", "description": "Glob pattern, e.g. \"**/*.go\"."},
			"path":    map[string]any{"type": "string", "description": "Directory to search in (default: the workspace root)."},
		}, "pattern"),
	}
}

func (t *globTool) parse(input json.RawMessage) (globInput, []globPat, target, error) {
	var in globInput
	if err := tools.Decode(input, &in); err != nil {
		return in, nil, target{}, err
	}
	pats, err := compileGlobs(in.Pattern)
	if err != nil {
		return in, nil, target{}, err
	}
	tg, err := t.s.resolveDir(in.Path)
	return in, pats, tg, err
}

// compileGlobs expands braces and compiles each alternative.
func compileGlobs(pattern string) ([]globPat, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, errors.New("pattern is required")
	}
	if len([]rune(pattern)) > maxPatternRunes {
		return nil, errors.New("pattern is too long")
	}
	var pats []globPat
	for _, alt := range expandBraces(pattern) {
		g, err := compileGlob(alt)
		if err != nil {
			return nil, err
		}
		pats = append(pats, g)
	}
	return pats, nil
}

func (t *globTool) Preview(ctx context.Context, input json.RawMessage) (p tools.Preview, err error) {
	defer guardPreview("glob", &err)
	in, _, tg, err := t.parse(input)
	if err != nil {
		return p, err
	}
	return readPreview(fmt.Sprintf("glob %s in %s", safeLine(in.Pattern, summaryQueryRunes), safeLine(tg.shown, summaryPathRunes)), tg), nil
}

func (t *globTool) Run(ctx context.Context, input json.RawMessage) (res tools.Result) {
	defer guardRun("glob", &res)
	_, pats, tg, err := t.parse(input)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	var results []string
	capped, hidden := false, 0
	matchAny := func(segs []string) bool {
		for _, g := range pats {
			if g.match(segs) {
				return true
			}
		}
		return false
	}
	descendAny := func(segs []string) bool {
		for _, g := range pats {
			if g.canDescend(segs) {
				return true
			}
		}
		return false
	}
	f, err := t.s.newFilter(ctx)
	if err != nil {
		return cancelled(ctx)
	}
	truncated, err := walk(ctx, tg.abs, f,
		func(abs, rel string, d fs.DirEntry) error {
			segs := strings.Split(rel, "/")
			if d.IsDir() {
				if !descendAny(segs) {
					return filepath.SkipDir // nothing below can match
				}
				return nil
			}
			if !matchAny(segs) {
				return nil
			}
			if len(results) == maxGlobResults {
				capped = true
				return errStop
			}
			results = append(results, t.s.ws.Rel(abs))
			return nil
		},
		func(rel string, isDir bool) {
			segs := strings.Split(rel, "/")
			if (isDir && descendAny(segs)) || (!isDir && matchAny(segs)) {
				hidden++
			}
		})
	if err != nil {
		if ctx.Err() != nil {
			return cancelled(ctx)
		}
		return tools.Errorf("%v", fileErr(err, tg.shown))
	}
	sort.Strings(results)
	var out strings.Builder
	if len(results) == 0 {
		out.WriteString("No files found.\n")
	}
	shown := 0
	for _, r := range results {
		if out.Len() > outputBudget {
			break
		}
		out.WriteString(safeLine(r, 1000) + "\n")
		shown++
	}
	var notes []string
	if shown < len(results) {
		notes = append(notes, fmt.Sprintf("output size limit reached: showed %d of %d results; use a narrower pattern or path", shown, len(results)))
	}
	if capped {
		notes = append(notes, fmt.Sprintf("stopped at %d results; use a narrower pattern or path", maxGlobResults))
	}
	if truncated {
		notes = append(notes, fmt.Sprintf("search stopped after %d entries; use a narrower path", walkLimit))
	}
	if hidden > 0 {
		notes = append(notes, hiddenNote(hidden))
	}
	notes = f.addNote(notes)
	return tools.Result{Output: finish(&out, notes)}
}

// ---- grep ----

type grepTool struct{ s *state }

type grepInput struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Include    string `json:"include"`
	IgnoreCase bool   `json:"ignore_case"`
	MaxResults int    `json:"max_results"`
}

// grepPlan is a validated grep call.
type grepPlan struct {
	in      grepInput
	re      *regexp.Regexp
	tg      target
	isFile  bool      // path names a single file
	include []globPat // nil = every file
	max     int
}

func (t *grepTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "grep",
		Description: "Search file contents with a regular expression (Go RE2 syntax: no lookaround or backreferences), line by line. " +
			"Output lines are \"path:line: text\" (paths relative to the workspace root, text cut at 300 characters). " +
			"path may be a directory (default: the workspace root) or one file. include filters file names by glob, e.g. \"*.go\" or \"*.{ts,tsx}\". " +
			"Stops at max_results matches (default 200). Skips binary files, files over 10 MiB, .git, node_modules and similar, " +
			"entries ignored by the root .gitignore, and files that may hold secrets; symbolic links are not followed.",
		Parameters: tools.Schema(map[string]any{
			"pattern":     map[string]any{"type": "string", "description": "Regular expression to search for."},
			"path":        map[string]any{"type": "string", "description": "Directory or file to search (default: the workspace root)."},
			"include":     map[string]any{"type": "string", "description": "Only search files whose name matches this glob, e.g. \"*.go\"."},
			"ignore_case": map[string]any{"type": "boolean", "description": "Case-insensitive search (default false)."},
			"max_results": map[string]any{"type": "integer", "description": "Maximum number of matching lines (default 200, at most 1000)."},
		}, "pattern"),
	}
}

func (t *grepTool) parse(input json.RawMessage) (grepPlan, error) {
	var p grepPlan
	if err := tools.Decode(input, &p.in); err != nil {
		return p, err
	}
	in := p.in
	if in.Pattern == "" {
		return p, errors.New("pattern is required")
	}
	if len([]rune(in.Pattern)) > maxPatternRunes {
		return p, errors.New("pattern is too long")
	}
	expr := in.Pattern
	if in.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return p, fmt.Errorf("invalid regular expression (Go RE2 syntax): %v", err)
	}
	p.re = re
	p.max = in.MaxResults
	if p.max <= 0 {
		p.max = defaultGrepMax
	}
	p.max = min(p.max, maxGrepMax)
	if strings.TrimSpace(in.Include) != "" {
		// A name pattern such as "*.go" matches at any depth.
		inc := in.Include
		if !strings.Contains(inc, "/") {
			inc = "**/" + inc
		}
		if p.include, err = compileGlobs(inc); err != nil {
			return p, fmt.Errorf("include: %v", err)
		}
	}
	dir := in.Path
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	if p.tg, err = t.s.resolve(dir); err != nil {
		return p, err
	}
	fi, err := os.Lstat(p.tg.abs)
	if err != nil {
		return p, fileErr(err, p.tg.shown)
	}
	if !fi.IsDir() {
		if err := kindErr(fi, p.tg.shown); err != nil {
			return p, err
		}
		p.isFile = true
	}
	return p, nil
}

func (t *grepTool) Preview(ctx context.Context, input json.RawMessage) (pv tools.Preview, err error) {
	defer guardPreview("grep", &err)
	p, err := t.parse(input)
	if err != nil {
		return pv, err
	}
	summary := fmt.Sprintf("grep %s in %s", safeLine(p.in.Pattern, summaryQueryRunes), safeLine(p.tg.shown, summaryPathRunes))
	if p.include != nil && !p.isFile {
		summary += " (" + safeLine(p.in.Include, summaryQueryRunes) + ")"
	}
	return readPreview(summary, p.tg), nil
}

// grepRun holds the state of one search.
type grepRun struct {
	p        grepPlan
	out      strings.Builder
	matches  int
	full     bool // hit max results or the output budget
	tooLarge int
}

func (t *grepTool) Run(ctx context.Context, input json.RawMessage) (res tools.Result) {
	defer guardRun("grep", &res)
	p, err := t.parse(input)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	g := &grepRun{p: p}
	if p.isFile {
		// Named directly: no ignore or secret filtering (the preview marked
		// a secret-looking file Sensitive, so the user approved this).
		data, _, err := readCapped(p.tg.abs, p.tg.shown, maxGrepFileBytes)
		if err != nil {
			return tools.Errorf("%v", err)
		}
		if isBinary(data) {
			return tools.Result{Output: fmt.Sprintf("(%s is a binary file; not searched)\n", p.tg.shown)}
		}
		g.search(p.tg.shown, data)
		return tools.Result{Output: g.finish(false, 0, "")}
	}

	f, err := t.s.newFilter(ctx)
	if err != nil {
		return cancelled(ctx)
	}
	hidden := 0
	truncated, err := walk(ctx, p.tg.abs, f,
		func(abs, rel string, d fs.DirEntry) error {
			// Only regular files: symlinks are never read through, so a
			// link pointing outside the workspace cannot leak its target.
			if !d.Type().IsRegular() || !g.included(rel) {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if info.Size() > maxGrepFileBytes {
				g.tooLarge++
				return nil
			}
			shown := t.s.ws.Rel(abs)
			data, _, err := readCapped(abs, shown, maxGrepFileBytes)
			if err != nil || isBinary(data) {
				return nil // vanished, unreadable or binary: skip
			}
			g.search(shown, data)
			if g.full {
				return errStop
			}
			return nil
		},
		func(rel string, isDir bool) {
			if (isDir && p.include == nil) || (!isDir && g.included(rel)) {
				hidden++
			}
		})
	if err != nil {
		if ctx.Err() != nil {
			return cancelled(ctx)
		}
		return tools.Errorf("%v", fileErr(err, p.tg.shown))
	}
	return tools.Result{Output: g.finish(truncated, hidden, f.note)}
}

// included applies the include filter to a path relative to the walk base.
func (g *grepRun) included(rel string) bool {
	if g.p.include == nil {
		return true
	}
	segs := strings.Split(rel, "/")
	for _, pat := range g.p.include {
		if pat.match(segs) {
			return true
		}
	}
	return false
}

// search appends the matching lines of one file.
func (g *grepRun) search(shown string, data []byte) {
	for lineNo := 1; len(data) > 0 && !g.full; lineNo++ {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if !g.p.re.Match(line) {
			continue
		}
		text, cut := cutRunes(strings.ToValidUTF8(string(line), "\uFFFD"), grepLineRunes)
		if cut {
			text += " …"
		}
		entry := fmt.Sprintf("%s:%d: %s\n", shown, lineNo, text)
		if g.out.Len()+len(entry) > outputBudget {
			g.full = true
			return
		}
		g.out.WriteString(entry)
		g.matches++
		if g.matches >= g.p.max {
			g.full = true
		}
	}
}

func (g *grepRun) finish(truncated bool, hidden int, gitignoreNote string) string {
	if g.matches == 0 {
		g.out.WriteString("No matches found.\n")
	}
	var notes []string
	if g.full {
		notes = append(notes, fmt.Sprintf("stopped after %d matches; there may be more (narrow the pattern, path or include, or raise max_results)", g.matches))
	}
	if g.tooLarge > 0 {
		notes = append(notes, plural(g.tooLarge, "file", "files")+" over 10 MiB skipped")
	}
	if truncated {
		notes = append(notes, fmt.Sprintf("search stopped after %d entries; use a narrower path", walkLimit))
	}
	if hidden > 0 {
		notes = append(notes, hiddenNote(hidden))
	}
	if gitignoreNote != "" {
		notes = append(notes, gitignoreNote)
	}
	return finish(&g.out, notes)
}
