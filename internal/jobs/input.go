package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits on gathering input.
const (
	commandTimeout = 10 * time.Minute
	maxCommandOut  = 8 << 20 // read at most this much of a command's output
	maxWalkFiles   = 50000   // stop walking a huge tree
	maxFileRead    = 4 << 20 // never read more of one file than this
)

// skipDirs are never walked into.
var skipDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true, "__pycache__": true}

// matchFiles returns the regular files under dir matching any pattern,
// as slash-separated paths relative to dir, sorted.
func matchFiles(dir string, patterns []string) ([]string, error) {
	var out []string
	count := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil // unreadable entry: skip it
		}
		if p == dir {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if skipDirs[name] || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // symlinks, devices, sockets
		}
		count++
		if count > maxWalkFiles {
			return errWalkLimit
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		for _, pat := range patterns {
			if globMatch(filepath.ToSlash(pat), rel) {
				out = append(out, rel)
				break
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWalkLimit) {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

var errWalkLimit = errors.New("too many files")

// globMatch matches a slash-separated path against a pattern in which "**"
// as a whole segment matches zero or more segments and other segments use
// path.Match syntax.
func globMatch(pattern, name string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegs(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			for i := 0; i <= len(name); i++ {
				if matchSegs(rest, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], name[0])
		if err != nil || !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// readText reads a file for the model. Binary files are refused.
// errBinary: the file is not text. It stays so until it changes.
var errBinary = errors.New("looks like a binary file")

func readText(dir, rel string) (string, error) {
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileRead+1))
	if err != nil {
		return "", err
	}
	truncated := false
	if len(data) > maxFileRead {
		data = data[:maxFileRead]
		truncated = true
	}
	if isBinary(data) {
		return "", fmt.Errorf("%s: %w", rel, errBinary)
	}
	s := string(data)
	if truncated {
		s += "\n[file cut at 4 MiB]\n"
	}
	return s, nil
}

// isBinary: a NUL byte, or mostly invalid UTF-8, in the first 8 KiB.
func isBinary(b []byte) bool {
	if len(b) > 8192 {
		b = b[:8192]
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return true
	}
	if len(b) == 0 {
		return false
	}
	bad := 0
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			bad++
		}
		b = b[size:]
	}
	return bad > 16
}

// runCommand runs a user-configured shell command in dir and returns its
// standard output (up to maxCommandOut).
func runCommand(ctx context.Context, dir, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	var out, errb limitedBuffer
	out.max, errb.max = maxCommandOut, 4096
	cmd.Stdout, cmd.Stderr = &out, &errb
	// Kill the whole process group on timeout, and stop waiting for
	// background children that keep the output pipes open.
	setProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("command did not finish within %s", commandTimeout)
	}
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg != "" {
			return "", fmt.Errorf("command failed: %v: %s", err, oneLine(msg, 300))
		}
		return "", fmt.Errorf("command failed: %v", err)
	}
	s := out.String()
	if out.dropped > 0 {
		s += fmt.Sprintf("\n[output cut: %d more bytes]\n", out.dropped)
	}
	return s, nil
}

// limitedBuffer keeps the first max bytes written and counts the rest.
// The buffer is a named field, not embedded: an embedded bytes.Buffer
// would give limitedBuffer a ReadFrom method that io.Copy (as os/exec
// uses) would call, bypassing the limit.
type limitedBuffer struct {
	buf     bytes.Buffer
	max     int
	dropped int
}

func (b *limitedBuffer) Len() int       { return b.buf.Len() }
func (b *limitedBuffer) String() string { return b.buf.String() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.max - b.Len()
	if room <= 0 {
		b.dropped += len(p)
		return len(p), nil
	}
	if len(p) > room {
		b.dropped += len(p) - room
		b.buf.Write(p[:room])
		return len(p), nil
	}
	return b.buf.Write(p)
}

// fit shortens s to at most max bytes by keeping its start and its end,
// cut at line breaks where possible, with a marker in between. Logs keep
// their newest lines; code keeps its top.
func fit(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	marker := fmt.Sprintf("\n[... %d bytes left out to fit the model ...]\n", len(s)-max)
	keep := max - len(marker)
	if keep < 2 {
		return validUTF8(s[:max]), true
	}
	head := s[:keep/2]
	if i := strings.LastIndexByte(head, '\n'); i > len(head)/2 {
		head = head[:i+1]
	}
	tail := s[len(s)-(keep-len(head)):]
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)/2 {
		tail = tail[i+1:]
	}
	return validUTF8(head) + marker + validUTF8(tail), true
}

// split cuts s into parts of at most max bytes at line breaks.
func split(s string, max int) []string {
	if len(s) <= max {
		return []string{s}
	}
	var parts []string
	for len(s) > max {
		cut := strings.LastIndexByte(s[:max], '\n')
		if cut <= 0 {
			cut = max
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			if cut == 0 {
				cut = max
			}
		} else {
			cut++
		}
		parts = append(parts, s[:cut])
		s = s[cut:]
	}
	if s != "" {
		parts = append(parts, s)
	}
	return parts
}

// validUTF8 drops a rune cut in half at either end.
func validUTF8(s string) string {
	return strings.ToValidUTF8(s, "")
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = validUTF8(s[:max]) + "..."
	}
	return s
}
