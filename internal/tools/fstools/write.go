package fstools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	maxEditBytes        = 10 << 20 // largest file write_file/edit_file handle
	newFilePreviewLines = 40       // lines of a new file shown when asking
)

// change is a planned write. Preview and Run compute it the same way; Run
// recomputes it from the current file rather than trusting the preview.
type change struct {
	tg     target
	exists bool
	old    string      // current content ("" for a new file)
	new    string      // content to write
	mode   fs.FileMode // permission bits for the written file
}

// loadExisting reads a file that is about to be replaced, enforcing the
// read-before-write rule. li is its current Lstat info.
func (s *state) loadExisting(tg target, li fs.FileInfo) (string, fs.FileMode, error) {
	if err := kindErr(li, tg.shown); err != nil {
		return "", 0, err
	}
	// The file is replaced by a rename, which only needs a writable
	// directory: respect a file explicitly marked read-only.
	if li.Mode().Perm()&0o222 == 0 {
		return "", 0, fmt.Errorf("%s is read-only (no write permission); it was not changed", tg.shown)
	}
	// Freshness is checked before the content is looked at: for a file the
	// model has not read (maybe a secret), no answer may depend on what is
	// in it (e.g. "old_string not found" would reveal a guess was wrong).
	if err := s.files.checkFresh(tg.abs, tg.shown, li); err != nil {
		return "", 0, err
	}
	data, fi, err := readCapped(tg.abs, tg.shown, maxEditBytes)
	if err != nil {
		return "", 0, err
	}
	// Again against the file actually opened, in case it changed meanwhile.
	if err := s.files.checkFresh(tg.abs, tg.shown, fi); err != nil {
		return "", 0, err
	}
	if isBinary(data) {
		return "", 0, fmt.Errorf("%s is a binary file; only text files can be changed with these tools", tg.shown)
	}
	// Keep the permission bits. As with a write in place, setuid, setgid
	// and sticky bits are not carried over.
	return string(data), fi.Mode().Perm(), nil
}

// apply performs a change that was planned in the same Run call.
func (s *state) apply(ch change) error {
	if !ch.exists {
		if err := os.MkdirAll(filepath.Dir(ch.tg.abs), 0o755); err != nil {
			return fileErr(err, ch.tg.shown)
		}
	}
	// Re-check confinement now that the directories exist: if anything along
	// the path was replaced by a symlink since it was resolved, refuse.
	again, err := s.ws.Resolve(ch.tg.abs)
	if err != nil {
		return err
	}
	if again != ch.tg.abs {
		return fmt.Errorf("%s changed while it was being written; try again", ch.tg.shown)
	}
	if !ch.exists {
		// Never replace content the model has not read.
		if _, err := os.Lstat(ch.tg.abs); err == nil {
			return fmt.Errorf("%s was just created by something else; call read_file on it first", ch.tg.shown)
		}
	}
	if err := writeAtomic(ch.tg.abs, []byte(ch.new), ch.mode); err != nil {
		return fileErr(err, ch.tg.shown)
	}
	fi, err := os.Lstat(ch.tg.abs)
	if err != nil {
		return fileErr(err, ch.tg.shown)
	}
	// thane wrote this version, so further edits need no new read.
	s.files.record(ch.tg.abs, fi)
	return nil
}

// preview describes a planned change for the approval prompt.
func (ch change) preview(verb string) tools.Preview {
	p := tools.Preview{Risk: tools.RiskWrite, SessionKey: "write"}
	name := safeLine(ch.tg.shown, 200)
	if !ch.exists {
		p.Summary = fmt.Sprintf("create %s (%d lines)", name, len(splitLines(ch.new)))
		p.Detail = safeText(newFileDetail(ch.tg.shown, ch.new))
	} else {
		d := computeDiff(toLF(ch.old), toLF(ch.new))
		added, removed := d.stat()
		p.Summary = fmt.Sprintf("%s %s (+%d -%d)", verb, name, added, removed)
		if strings.Contains(ch.old, "\r\n") != strings.Contains(ch.new, "\r\n") {
			p.Summary += " (line endings change)"
		}
		p.Detail = safeText(d.unified(ch.tg.shown))
		if p.Detail == "" {
			p.Detail = "(content unchanged)"
		}
	}
	switch {
	case inGitDir(ch.tg.shown):
		// Files under .git (hooks, config) can make git run programs, so
		// writing them is never automatic, even in auto-edit or yolo mode.
		// Checked first: .git/config also looks like a secret, but for a
		// write the bigger risk is what git will run.
		p.Sensitive = true
		p.Summary = "DANGEROUS: " + p.Summary
	case ch.tg.sensitive:
		p.Sensitive = true
		p.Summary = "SECRETS: " + p.Summary
	}
	return p
}

// inGitDir reports whether a path has a ".git" component (case-insensitive,
// since macOS and Windows file systems usually are).
func inGitDir(p string) bool {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

// newFileDetail shows the first lines of a file about to be created.
func newFileDetail(name, content string) string {
	lines := splitLines(toLF(content))
	if len(lines) == 0 {
		return "(empty file)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n@@ -0,0 +%s @@\n", name, hunkRange(0, len(lines)))
	for i, l := range lines {
		if i == newFilePreviewLines {
			fmt.Fprintf(&b, "… (%d more lines)\n", len(lines)-i)
			break
		}
		b.WriteString("+" + strings.TrimSuffix(l, "\n") + "\n")
	}
	return b.String()
}

// ---- write_file ----

type writeFile struct{ s *state }

func (t *writeFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "write_file",
		Description: "Create a file, or replace the whole content of an existing one. Parent directories are created as needed. " +
			"An existing file must have been read with read_file first (and not changed since). " +
			"Prefer edit_file for changing part of a file.",
		Parameters: tools.Schema(map[string]any{
			"path":    map[string]any{"type": "string", "description": "File path, relative to the workspace root or absolute."},
			"content": map[string]any{"type": "string", "description": "The complete new content of the file."},
		}, "path", "content"),
	}
}

func (s *state) planWrite(input json.RawMessage) (change, error) {
	var in struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := tools.Decode(input, &in); err != nil {
		return change{}, err
	}
	switch {
	case strings.TrimSpace(in.Path) == "":
		return change{}, errors.New("path is required")
	case in.Content == nil:
		return change{}, errors.New(`content is required (use "" for an empty file)`)
	case len(*in.Content) > maxEditBytes:
		return change{}, fmt.Errorf("content is too large (%s; limit %s)", humanSize(int64(len(*in.Content))), humanSize(maxEditBytes))
	}
	tg, err := s.resolve(in.Path)
	if err != nil {
		return change{}, err
	}
	ch := change{tg: tg, new: *in.Content, mode: 0o644}
	li, err := os.Lstat(tg.abs)
	if errors.Is(err, fs.ErrNotExist) {
		return ch, nil // a new file
	}
	if err != nil {
		return change{}, fileErr(err, tg.shown)
	}
	old, mode, err := s.loadExisting(tg, li)
	if err != nil {
		return change{}, err
	}
	ch.exists, ch.old, ch.mode = true, old, mode
	// Keep Windows line endings when the model wrote plain "\n" text.
	if isCRLF(old) && !strings.Contains(ch.new, "\r") {
		ch.new = toCRLF(ch.new)
	}
	return ch, nil
}

func (t *writeFile) Preview(ctx context.Context, input json.RawMessage) (p tools.Preview, err error) {
	defer guardPreview("write_file", &err)
	ch, err := t.s.planWrite(input)
	if err != nil {
		return p, err
	}
	return ch.preview("overwrite"), nil
}

func (t *writeFile) Run(ctx context.Context, input json.RawMessage) (res tools.Result) {
	defer guardRun("write_file", &res)
	if ctx.Err() != nil {
		return cancelled(ctx)
	}
	ch, err := t.s.planWrite(input)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if err := t.s.apply(ch); err != nil {
		return tools.Errorf("%v", err)
	}
	if !ch.exists {
		return tools.Result{Output: fmt.Sprintf("Created %s (%d lines).", ch.tg.shown, len(splitLines(ch.new)))}
	}
	added, removed := DiffStat(toLF(ch.old), toLF(ch.new))
	return tools.Result{Output: fmt.Sprintf("Wrote %s (+%d -%d lines).", ch.tg.shown, added, removed)}
}

// ---- edit_file ----

type editFile struct{ s *state }

func (t *editFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "edit_file",
		Description: "Replace exact text in a file. old_string must match the file exactly (including indentation and line breaks; " +
			"do not include the line numbers shown by read_file) and must occur exactly once, unless replace_all is true. " +
			"The file must have been read with read_file first (and not changed since).",
		Parameters: tools.Schema(map[string]any{
			"path":        map[string]any{"type": "string", "description": "File path, relative to the workspace root or absolute."},
			"old_string":  map[string]any{"type": "string", "description": "The exact text to replace."},
			"new_string":  map[string]any{"type": "string", "description": "The replacement text (may be empty to delete)."},
			"replace_all": map[string]any{"type": "boolean", "description": "Replace every occurrence instead of exactly one (default false)."},
		}, "path", "old_string", "new_string"),
	}
}

// planEdit plans an edit and returns how many occurrences it replaces.
func (s *state) planEdit(input json.RawMessage) (change, int, error) {
	var in struct {
		Path       string  `json:"path"`
		OldString  *string `json:"old_string"`
		NewString  *string `json:"new_string"`
		ReplaceAll bool    `json:"replace_all"`
	}
	if err := tools.Decode(input, &in); err != nil {
		return change{}, 0, err
	}
	switch {
	case strings.TrimSpace(in.Path) == "":
		return change{}, 0, errors.New("path is required")
	case in.OldString == nil || *in.OldString == "":
		return change{}, 0, errors.New("old_string is required and must not be empty (use write_file to create a file)")
	case in.NewString == nil:
		return change{}, 0, errors.New(`new_string is required (use "" to delete old_string)`)
	case *in.OldString == *in.NewString:
		return change{}, 0, errors.New("old_string and new_string are identical; nothing would change")
	}
	tg, err := s.resolve(in.Path)
	if err != nil {
		return change{}, 0, err
	}
	li, err := os.Lstat(tg.abs)
	if errors.Is(err, fs.ErrNotExist) {
		return change{}, 0, fmt.Errorf("%s does not exist; use write_file to create it", tg.shown)
	}
	if err != nil {
		return change{}, 0, fileErr(err, tg.shown)
	}
	old, mode, err := s.loadExisting(tg, li)
	if err != nil {
		return change{}, 0, err
	}

	find, repl, content := *in.OldString, *in.NewString, old
	// read_file shows lines without their "\r", so for a CRLF file match the
	// model's "\n" text against an LF view and convert the result back.
	crlf := isCRLF(old) && !strings.Contains(find, "\r")
	if crlf {
		content, repl = toLF(old), toLF(repl)
	}
	count := strings.Count(content, find)
	switch {
	case count == 0:
		return change{}, 0, notFoundErr(tg.shown, content, find)
	case count > 1 && !in.ReplaceAll:
		return change{}, 0, fmt.Errorf("old_string occurs %d times in %s (at lines %s); include more surrounding lines to make it unique, or set replace_all to true to change every occurrence",
			count, tg.shown, matchLines(content, find, count))
	}
	n := 1
	if in.ReplaceAll {
		n = -1
	}
	updated := strings.Replace(content, find, repl, n)
	if crlf {
		updated = toCRLF(updated)
	}
	if updated == old {
		return change{}, 0, errors.New("the edit would not change the file")
	}
	if !in.ReplaceAll {
		count = 1
	}
	return change{tg: tg, exists: true, old: old, new: updated, mode: mode}, count, nil
}

// notFoundErr explains a failed match and suggests the likely fix.
func notFoundErr(shown, content, find string) error {
	hint := "read the file again and copy the text exactly, including indentation and line breaks (the line numbers and tab added by read_file are not part of the file)"
	if t := strings.TrimSpace(find); t != "" && t != find && strings.Contains(content, t) {
		hint = "the text exists with different leading or trailing whitespace; copy it exactly, including indentation"
	} else if strings.Contains(content, "\r\n") && strings.Contains(find, "\n") {
		hint = `the file mixes line endings; include the "\r" before "\n" where the file has it, or replace a single line at a time`
	}
	return fmt.Errorf("old_string was not found in %s; %s", shown, hint)
}

// matchLines lists the line numbers where the first few of count
// non-overlapping occurrences of find start.
func matchLines(content, find string, count int) string {
	const show = 10
	var nums []string
	line, pos := 1, 0
	for len(nums) < show {
		i := strings.Index(content[pos:], find)
		if i < 0 {
			break
		}
		line += strings.Count(content[pos:pos+i], "\n")
		nums = append(nums, strconv.Itoa(line))
		line += strings.Count(find, "\n")
		pos += i + len(find)
	}
	s := strings.Join(nums, ", ")
	if count > len(nums) {
		s += ", …"
	}
	return s
}

func (t *editFile) Preview(ctx context.Context, input json.RawMessage) (p tools.Preview, err error) {
	defer guardPreview("edit_file", &err)
	ch, _, err := t.s.planEdit(input)
	if err != nil {
		return p, err
	}
	return ch.preview("edit"), nil
}

func (t *editFile) Run(ctx context.Context, input json.RawMessage) (res tools.Result) {
	defer guardRun("edit_file", &res)
	if ctx.Err() != nil {
		return cancelled(ctx)
	}
	ch, count, err := t.s.planEdit(input)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if err := t.s.apply(ch); err != nil {
		return tools.Errorf("%v", err)
	}
	added, removed := DiffStat(toLF(ch.old), toLF(ch.new))
	what := "1 occurrence"
	if count != 1 {
		what = fmt.Sprintf("%d occurrences", count)
	}
	return tools.Result{Output: fmt.Sprintf("Edited %s: replaced %s (+%d -%d lines).", ch.tg.shown, what, added, removed)}
}
