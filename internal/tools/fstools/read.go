package fstools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/llm"
	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	defaultReadLimit = 2000 // lines returned when no limit is given
	maxReadLimit     = 1 << 20
	maxLineRunes     = 2000 // longer lines are cut
	// outputBudget keeps read_file/grep/list output a little under the
	// agent's own cap, so the tool can say where to continue.
	outputBudget = tools.MaxOutput - 1000
)

type readFile struct{ s *state }

type readInput struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

func (t *readFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "read_file",
		Description: "Read a text file. Lines are numbered like `cat -n` (the number and the tab after it are not part of the file). " +
			"Returns up to 2000 lines starting at offset; use offset and limit to page through long files. " +
			"Lines longer than 2000 characters are cut. Directories and binary files are refused. " +
			"A file must be read before write_file may overwrite it or edit_file may change it.",
		Parameters: tools.Schema(map[string]any{
			"path":   map[string]any{"type": "string", "description": "File path, relative to the workspace root or absolute."},
			"offset": map[string]any{"type": "integer", "description": "1-based line number to start at (default 1)."},
			"limit":  map[string]any{"type": "integer", "description": "Maximum number of lines to return (default 2000)."},
		}, "path"),
	}
}

func (t *readFile) parse(input json.RawMessage) (readInput, target, error) {
	var in readInput
	if err := tools.Decode(input, &in); err != nil {
		return in, target{}, err
	}
	if strings.TrimSpace(in.Path) == "" {
		return in, target{}, errors.New("path is required")
	}
	if in.Offset < 0 || in.Limit < 0 {
		return in, target{}, errors.New("offset and limit must not be negative")
	}
	if in.Offset == 0 {
		in.Offset = 1
	}
	if in.Limit == 0 {
		in.Limit = defaultReadLimit
	}
	// The output size budget is the real limit; this only keeps the
	// line arithmetic below far from overflowing.
	in.Offset, in.Limit = min(in.Offset, math.MaxInt32), min(in.Limit, maxReadLimit)
	tg, err := t.s.resolve(in.Path)
	return in, tg, err
}

func (t *readFile) Preview(ctx context.Context, input json.RawMessage) (p tools.Preview, err error) {
	defer guardPreview("read_file", &err)
	in, tg, err := t.parse(input)
	if err != nil {
		return p, err
	}
	fi, err := os.Lstat(tg.abs)
	if err != nil {
		return p, fileErr(err, tg.shown)
	}
	if err := kindErr(fi, tg.shown); err != nil {
		return p, err
	}
	summary := "read " + safeLine(tg.shown, 200)
	if in.Offset > 1 || in.Limit != defaultReadLimit {
		summary += fmt.Sprintf(" (lines %d-%d)", in.Offset, in.Offset+in.Limit-1)
	}
	if tg.sensitive {
		summary = "SECRETS: " + summary
	}
	return tools.Preview{Risk: tools.RiskRead, Summary: summary, Sensitive: tg.sensitive}, nil
}

func (t *readFile) Run(ctx context.Context, input json.RawMessage) (res tools.Result) {
	defer guardRun("read_file", &res)
	in, tg, err := t.parse(input)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	f, fi, err := openRegular(tg.abs, tg.shown)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64<<10)
	// Peek's error only means the file is shorter than binarySniff; a real
	// read error shows up again below.
	head, _ := br.Peek(binarySniff)
	if isBinary(head) {
		return tools.Errorf("%s looks like a binary file (%s); read_file only shows text", tg.shown, humanSize(fi.Size()))
	}

	var out strings.Builder
	lineNo, shown := 0, 0
	more, full := false, false
	for {
		if ctx.Err() != nil {
			return cancelled(ctx)
		}
		line, cut, err := nextLine(br, maxLineRunes*utf8.UTFMax)
		if err == io.EOF {
			break
		}
		if err != nil {
			return tools.Errorf("reading %s: %v", tg.shown, err)
		}
		lineNo++
		if lineNo < in.Offset {
			continue
		}
		if shown == in.Limit {
			more = true
			break
		}
		text := strings.ToValidUTF8(strings.TrimSuffix(string(line), "\r"), "\uFFFD")
		text, cut2 := cutRunes(text, maxLineRunes)
		if cut || cut2 {
			text += " … [line cut at 2000 characters]"
		}
		entry := fmt.Sprintf("%6d\t%s\n", lineNo, text)
		if shown > 0 && out.Len()+len(entry) > outputBudget {
			more, full = true, true
			break
		}
		out.WriteString(entry)
		shown++
	}
	if lineNo > 0 && shown == 0 {
		return tools.Errorf("offset %d is past the end of %s (%d lines)", in.Offset, tg.shown, lineNo)
	}
	// The model has now seen (part of) this version of the file, which
	// allows write_file/edit_file on it until it changes.
	t.s.files.record(tg.abs, fi)
	if lineNo == 0 {
		return tools.Result{Output: fmt.Sprintf("(%s is empty)", tg.shown)}
	}
	if more {
		last := in.Offset + shown - 1
		why := "more lines follow"
		if full {
			why = "output size limit reached"
		}
		fmt.Fprintf(&out, "[%s: showed lines %d-%d of a %s file; call read_file with offset=%d to continue]\n",
			why, in.Offset, last, humanSize(fi.Size()), last+1)
	}
	return tools.Result{Output: out.String()}
}

// nextLine reads the next line from br without its "\n", keeping at most
// keep bytes of it (the rest is read and discarded; cut reports that). It
// returns io.EOF only when nothing is left.
func nextLine(br *bufio.Reader, keep int) (line []byte, cut bool, err error) {
	for {
		chunk, err := br.ReadSlice('\n')
		done := err == nil // chunk ends with '\n'
		if done {
			chunk = chunk[:len(chunk)-1]
		}
		if room := keep - len(line); len(chunk) > room {
			line = append(line, chunk[:room]...)
			cut = true
		} else {
			line = append(line, chunk...)
		}
		switch {
		case done:
			return line, cut, nil
		case err == bufio.ErrBufferFull:
			continue // the line goes on
		case err == io.EOF:
			if len(line) == 0 && !cut {
				return nil, false, io.EOF
			}
			return line, cut, nil // last line without "\n"
		default:
			return nil, false, err
		}
	}
}
