package fstools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TeeScape/thane-agent/internal/tools"
)

func TestNewOrderAndSpecs(t *testing.T) {
	e := newEnv(t)
	var names []string
	for _, tl := range New(e.ws) {
		spec := tl.Spec()
		names = append(names, spec.Name)
		var schema map[string]any
		if err := json.Unmarshal(spec.Parameters, &schema); err != nil || schema["type"] != "object" {
			t.Errorf("%s: bad schema %s", spec.Name, spec.Parameters)
		}
		if spec.Description == "" {
			t.Errorf("%s: no description", spec.Name)
		}
	}
	want := "read_file write_file edit_file list_dir glob grep"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("tools = %s, want %s", got, want)
	}
}

func TestReadBasic(t *testing.T) {
	e := newEnv(t)
	e.put("a.txt", "alpha\nbeta\ngamma\n")
	got := e.ok("read_file", args{"path": "a.txt"})
	if want := "     1\talpha\n     2\tbeta\n     3\tgamma\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	p := e.mustPreview("read_file", args{"path": "a.txt"})
	if p.Risk != tools.RiskRead || p.Sensitive || p.Summary != "read a.txt" {
		t.Fatalf("preview = %+v", p)
	}
	// Absolute paths inside the workspace work too.
	e.ok("read_file", args{"path": filepath.Join(e.root, "a.txt")})
}

func TestReadVariants(t *testing.T) {
	e := newEnv(t)
	e.put("noeol.txt", "one\ntwo")
	e.put("crlf.txt", "one\r\ntwo\r\n")
	e.put("thai.txt", "สวัสดีครับ\nภาษาไทย 日本語\n")
	e.put("empty.txt", "")
	e.put("bad.txt", "ok\xff\xfe\n")

	if got := e.ok("read_file", args{"path": "noeol.txt"}); got != "     1\tone\n     2\ttwo\n" {
		t.Errorf("noeol: %q", got)
	}
	if got := e.ok("read_file", args{"path": "crlf.txt"}); got != "     1\tone\n     2\ttwo\n" {
		t.Errorf("crlf: %q", got)
	}
	if got := e.ok("read_file", args{"path": "thai.txt"}); got != "     1\tสวัสดีครับ\n     2\tภาษาไทย 日本語\n" {
		t.Errorf("thai: %q", got)
	}
	if got := e.ok("read_file", args{"path": "empty.txt"}); !strings.Contains(got, "empty") {
		t.Errorf("empty: %q", got)
	}
	if got := e.ok("read_file", args{"path": "bad.txt"}); !utf8.ValidString(got) || !strings.Contains(got, "ok\uFFFD") {
		t.Errorf("invalid utf-8 not replaced: %q", got)
	}
}

func TestReadOffsetLimit(t *testing.T) {
	e := newEnv(t)
	e.put("n.txt", lines(1, 10))
	got := e.ok("read_file", args{"path": "n.txt", "offset": 3, "limit": 2})
	contains(t, got, "     3\t3\n     4\t4\n")
	notContains(t, got, "\t5\n")
	contains(t, got, "offset=5")
	// Reading to the end has no continuation note.
	got = e.ok("read_file", args{"path": "n.txt", "offset": 9})
	if got != "     9\t9\n    10\t10\n" {
		t.Errorf("tail: %q", got)
	}
	e.fail("read_file", args{"path": "n.txt", "offset": 11}, "past the end")
	e.fail("read_file", args{"path": "n.txt", "offset": -1}, "negative")
	p := e.mustPreview("read_file", args{"path": "n.txt", "offset": 3, "limit": 2})
	if p.Summary != "read n.txt (lines 3-4)" {
		t.Errorf("summary %q", p.Summary)
	}
}

func TestReadLongLinesAndBigFiles(t *testing.T) {
	e := newEnv(t)
	e.put("long.txt", strings.Repeat("x", 5000)+"\nshort\n")
	e.put("longthai.txt", strings.Repeat("ก", 3000)+"\n")
	got := e.ok("read_file", args{"path": "long.txt"})
	contains(t, got, "     1\t"+strings.Repeat("x", 2000)+" … [line cut")
	notContains(t, got, strings.Repeat("x", 2001))
	contains(t, got, "     2\tshort\n")
	got = e.ok("read_file", args{"path": "longthai.txt"})
	contains(t, got, strings.Repeat("ก", 2000)+" … [line cut")
	notContains(t, got, strings.Repeat("ก", 2001))

	// 3000 lines of ~100 bytes: output stops at the size budget and says
	// where to continue.
	var b strings.Builder
	for i := 1; i <= 3000; i++ {
		fmt.Fprintf(&b, "%04d %s\n", i, strings.Repeat("y", 95))
	}
	e.put("big.txt", b.String())
	got = e.ok("read_file", args{"path": "big.txt"})
	if len(got) > tools.MaxOutput {
		t.Fatalf("output %d bytes exceeds MaxOutput", len(got))
	}
	contains(t, got, "output size limit reached")
	lastLine := strings.Count(got, "\n") - 1 // minus the note
	contains(t, got, fmt.Sprintf("offset=%d", lastLine+1))
	contains(t, got, fmt.Sprintf("%6d\t%04d ", lastLine, lastLine))
	// Continuing from there works.
	next := e.ok("read_file", args{"path": "big.txt", "offset": lastLine + 1, "limit": 1})
	contains(t, next, fmt.Sprintf("%6d\t%04d ", lastLine+1, lastLine+1))
}

func TestReadRefusals(t *testing.T) {
	e := newEnv(t)
	e.put("bin.dat", "abc\x00def")
	e.put("dir/x.txt", "x")
	e.fail("read_file", args{"path": "bin.dat"}, "binary")
	e.fail("read_file", args{"path": "dir"}, "directory")
	e.fail("read_file", args{"path": "missing.txt"}, "does not exist")
	e.fail("read_file", args{}, "path is required")
	e.fail("read_file", json.RawMessage(`[1]`), "JSON object")
	e.fail("read_file", json.RawMessage(`{"path": 5}`), "invalid arguments")
	if _, err := e.preview("read_file", args{"path": "dir"}); err == nil {
		t.Error("preview of a directory should fail")
	}
	if _, err := e.preview("read_file", args{"path": "missing.txt"}); err == nil {
		t.Error("preview of a missing file should fail")
	}
}

func TestReadEscapes(t *testing.T) {
	e := newEnv(t)
	out := outsideDir(t)
	if err := os.WriteFile(filepath.Join(out, "secret.txt"), []byte("TOP SECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.symlink(filepath.Join(out, "secret.txt"), "filelink.txt")
	e.symlink(out, "dirlink")
	e.symlink("../../../../../../../../"+strings.TrimPrefix(out, "/")+"/secret.txt", "rellink.txt")

	for _, p := range []string{
		"../secret.txt",
		filepath.Join(out, "secret.txt"),
		"sub/../../secret.txt",
		"filelink.txt",
		"dirlink/secret.txt",
		"rellink.txt",
		"~/secret.txt",
		"/etc/passwd",
	} {
		r := e.run("read_file", args{"path": p})
		if !r.IsError || strings.Contains(r.Output, "TOP SECRET") {
			t.Errorf("read %q escaped the workspace: %q", p, r.Output)
		}
		if _, err := e.preview("read_file", args{"path": p}); err == nil {
			t.Errorf("preview %q accepted", p)
		}
	}
	// A symlink to a file inside the workspace is fine.
	e.put("real.txt", "inside\n")
	e.symlink("real.txt", "inlink.txt")
	contains(t, e.ok("read_file", args{"path": "inlink.txt"}), "inside")
}

func TestReadSensitive(t *testing.T) {
	e := newEnv(t)
	e.put(".env", "KEY=1\n")
	e.put("certs/server.key", "k\n")
	e.put("notes.txt", "n\n")
	e.symlink(".env", "innocent.txt")
	for _, p := range []string{".env", "certs/server.key", "innocent.txt"} {
		pv := e.mustPreview("read_file", args{"path": p})
		if !pv.Sensitive || !strings.HasPrefix(pv.Summary, "SECRETS: ") {
			t.Errorf("%s: preview %+v not sensitive", p, pv)
		}
	}
	if pv := e.mustPreview("read_file", args{"path": "notes.txt"}); pv.Sensitive {
		t.Error("notes.txt marked sensitive")
	}
}

func TestPreviewHasNoSideEffects(t *testing.T) {
	e := newEnv(t)
	e.put("a.txt", "old\n")
	// Previewing a read does not count as reading.
	e.mustPreview("read_file", args{"path": "a.txt"})
	e.fail("write_file", args{"path": "a.txt", "content": "new\n"}, "read_file")
	// Previewing writes and edits changes nothing on disk.
	e.ok("read_file", args{"path": "a.txt"})
	e.mustPreview("write_file", args{"path": "a.txt", "content": "new\n"})
	e.mustPreview("edit_file", args{"path": "a.txt", "old_string": "old", "new_string": "new"})
	e.mustPreview("write_file", args{"path": "deep/dir/new.txt", "content": "x\n"})
	if e.get("a.txt") != "old\n" || e.exists("deep") {
		t.Fatal("preview changed the disk")
	}
}

func TestBadInputNeverPanics(t *testing.T) {
	e := newEnv(t)
	e.put("a.txt", "a\n")
	inputs := []string{``, `null`, `[]`, `"x"`, `{}`, `{"path":null}`, `{"path":"\u0000"}`, `{"path":"a.txt","offset":"1"}`,
		`{"path":"a.txt","limit":1e99}`, `{"pattern":"("}`, `{"pattern":"[","path":"."}`, `{"path":"a.txt","old_string":null}`,
		`{"path":"a.txt","content":5}`, `{"pattern":"a","max_results":-5}`, `{"pattern":"a","include":"["}`, `{"path":"   "}`}
	for name, tl := range e.tools {
		for _, in := range inputs {
			r := e.run(name, json.RawMessage(in))
			if _, err := tl.Preview(context.Background(), json.RawMessage(in)); err != nil && strings.Contains(err.Error(), "internal error") {
				t.Errorf("%s preview %s panicked: %v", name, in, err)
			}
			_ = r
		}
	}
}

func TestSensitiveIgnoresCase(t *testing.T) {
	e := newEnv(t)
	e.put(".AWS/config", "x\n")
	e.put("Keys/ID_RSA", "x\n")
	for _, p := range []string{".AWS/config", "Keys/ID_RSA"} {
		if pv := e.mustPreview("read_file", args{"path": p}); !pv.Sensitive {
			t.Errorf("%s not sensitive", p)
		}
	}
	got := e.ok("glob", args{"pattern": "**/*"})
	notContains(t, got, ".AWS")
	notContains(t, got, "ID_RSA")
}
