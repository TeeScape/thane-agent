package fstools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/tools"
)

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestWriteCreate(t *testing.T) {
	e := newEnv(t)
	a := args{"path": "a/b/new.txt", "content": "line1\nline2\n"}
	p := e.mustPreview("write_file", a)
	if p.Risk != tools.RiskWrite || p.Summary != "create a/b/new.txt (2 lines)" || p.SessionKey != "write" || p.Sensitive {
		t.Fatalf("preview %+v", p)
	}
	contains(t, p.Detail, "+++ b/a/b/new.txt\n@@ -0,0 +1,2 @@\n+line1\n+line2\n")
	contains(t, e.ok("write_file", a), "Created a/b/new.txt (2 lines)")
	if got := e.get("a/b/new.txt"); got != "line1\nline2\n" {
		t.Fatalf("content %q", got)
	}
	if m := mode(t, filepath.Join(e.root, "a/b/new.txt")); m != 0o644 {
		t.Fatalf("mode %v", m)
	}
	// thane wrote it, so it may overwrite it without reading.
	e.ok("write_file", args{"path": "a/b/new.txt", "content": "v2\n"})
	if got := e.get("a/b/new.txt"); got != "v2\n" {
		t.Fatalf("content %q", got)
	}
	// Empty content is allowed; no temp files are left behind.
	e.ok("write_file", args{"path": "empty.txt", "content": ""})
	entries, _ := os.ReadDir(filepath.Join(e.root, "a/b"))
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".thane-") {
			t.Fatalf("temp file left: %s", en.Name())
		}
	}
}

func TestWriteNewFilePreviewIsCapped(t *testing.T) {
	e := newEnv(t)
	p := e.mustPreview("write_file", args{"path": "big.txt", "content": lines(1, 100)})
	contains(t, p.Detail, "+40\n… (60 more lines)")
	notContains(t, p.Detail, "+41\n")
}

func TestWriteRequiresRead(t *testing.T) {
	e := newEnv(t)
	e.put("a.txt", "original\n")
	e.fail("write_file", args{"path": "a.txt", "content": "x\n"}, "call read_file on it first")
	if _, err := e.preview("write_file", args{"path": "a.txt", "content": "x\n"}); err == nil {
		t.Fatal("preview should refuse an unread file")
	}
	if e.get("a.txt") != "original\n" {
		t.Fatal("file changed")
	}
	e.ok("read_file", args{"path": "a.txt"})
	p := e.mustPreview("write_file", args{"path": "a.txt", "content": "x\n"})
	if p.Summary != "overwrite a.txt (+1 -1)" {
		t.Errorf("summary %q", p.Summary)
	}
	contains(t, p.Detail, "-original\n+x\n")
	contains(t, e.ok("write_file", args{"path": "a.txt", "content": "x\n"}), "Wrote a.txt (+1 -1 lines)")
	if e.get("a.txt") != "x\n" {
		t.Fatal("not written")
	}
}

func TestStaleRead(t *testing.T) {
	e := newEnv(t)
	e.put("a.txt", "one\n")
	e.ok("read_file", args{"path": "a.txt"})
	// Same size, different content and mtime: the user edited it.
	e.put("a.txt", "two\n")
	e.touchLater("a.txt")
	e.fail("write_file", args{"path": "a.txt", "content": "x\n"}, "changed since it was last read")
	e.fail("edit_file", args{"path": "a.txt", "old_string": "two", "new_string": "x"}, "changed since it was last read")
	if e.get("a.txt") != "two\n" {
		t.Fatal("stale write went through")
	}
	// Different size, same mtime.
	e.ok("read_file", args{"path": "a.txt"})
	fi, _ := os.Stat(filepath.Join(e.root, "a.txt"))
	e.put("a.txt", "three\n")
	os.Chtimes(filepath.Join(e.root, "a.txt"), fi.ModTime(), fi.ModTime())
	e.fail("edit_file", args{"path": "a.txt", "old_string": "three", "new_string": "x"}, "changed since")
	// Reading again makes it writable.
	e.ok("read_file", args{"path": "a.txt"})
	e.ok("edit_file", args{"path": "a.txt", "old_string": "three", "new_string": "x"})
	if e.get("a.txt") != "x\n" {
		t.Fatal("edit after re-read failed")
	}
}

func TestWriteKeepsModeAndLineEndings(t *testing.T) {
	e := newEnv(t)
	script := e.put("run.sh", "#!/bin/sh\r\necho hi\r\n")
	if err := os.Chmod(script, 0o750); err != nil {
		t.Fatal(err)
	}
	e.ok("read_file", args{"path": "run.sh"})
	e.ok("write_file", args{"path": "run.sh", "content": "#!/bin/sh\necho bye\n"})
	if got := e.get("run.sh"); got != "#!/bin/sh\r\necho bye\r\n" {
		t.Fatalf("line endings not kept: %q", got)
	}
	if m := mode(t, script); m != 0o750 {
		t.Fatalf("mode %v, want 0750", m)
	}
	secret := e.put("private.txt", "a\n")
	os.Chmod(secret, 0o600)
	e.ok("read_file", args{"path": "private.txt"})
	e.ok("edit_file", args{"path": "private.txt", "old_string": "a", "new_string": "b"})
	if m := mode(t, secret); m != 0o600 {
		t.Fatalf("mode %v, want 0600", m)
	}
}

func TestWriteEscapes(t *testing.T) {
	e := newEnv(t)
	out := outsideDir(t)
	victim := filepath.Join(out, "victim.txt")
	os.WriteFile(victim, []byte("keep\n"), 0o644)
	e.symlink(out, "dirlink")
	e.symlink(victim, "filelink.txt")

	for _, p := range []string{"../evil.txt", filepath.Join(out, "evil.txt"), "dirlink/evil.txt", "dirlink/new/evil.txt", "filelink.txt", "~/evil.txt"} {
		e.fail("write_file", args{"path": p, "content": "pwned\n"}, "")
		if _, err := e.preview("write_file", args{"path": p, "content": "pwned\n"}); err == nil {
			t.Errorf("preview of %q accepted", p)
		}
		e.fail("edit_file", args{"path": p, "old_string": "keep", "new_string": "pwned"}, "")
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 1 {
		t.Fatalf("files created outside the workspace: %v", entries)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep\n" {
		t.Fatal("outside file modified")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(e.root), "evil.txt")); err == nil {
		t.Fatal("file created next to the workspace")
	}
}

func TestWriteThroughInsideSymlink(t *testing.T) {
	e := newEnv(t)
	e.put("real.txt", "a\n")
	e.symlink("real.txt", "link.txt")
	e.ok("read_file", args{"path": "link.txt"})
	e.ok("write_file", args{"path": "link.txt", "content": "b\n"})
	if e.get("real.txt") != "b\n" {
		t.Fatal("target not written")
	}
	if fi, _ := os.Lstat(filepath.Join(e.root, "link.txt")); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced")
	}
}

func TestWriteRefusals(t *testing.T) {
	e := newEnv(t)
	e.put("dir/x.txt", "x")
	e.put("file.txt", "f")
	e.fail("write_file", args{"path": "dir", "content": "x"}, "directory")
	e.fail("write_file", args{"path": "a.txt"}, "content is required")
	e.fail("write_file", args{"content": "x"}, "path is required")
	e.fail("write_file", args{"path": "file.txt/sub.txt", "content": "x"}, "")
	e.fail("write_file", args{"path": "huge.txt", "content": strings.Repeat("x", maxEditBytes+1)}, "too large")
}

func TestWriteSensitivePreviews(t *testing.T) {
	e := newEnv(t)
	p := e.mustPreview("write_file", args{"path": ".env", "content": "K=1\n"})
	if !p.Sensitive || !strings.HasPrefix(p.Summary, "SECRETS: ") {
		t.Errorf(".env preview %+v", p)
	}
	for _, path := range []string{".git/hooks/pre-commit", ".GIT/config", "sub/.git/config"} {
		p = e.mustPreview("write_file", args{"path": path, "content": "x\n"})
		if !p.Sensitive || !strings.HasPrefix(p.Summary, "DANGEROUS: ") {
			t.Errorf("%s preview %+v", path, p)
		}
	}
	if p := e.mustPreview("write_file", args{"path": "src/git.go", "content": "x\n"}); p.Sensitive {
		t.Error("ordinary file marked sensitive")
	}
}

func TestPreviewDetailIsTerminalSafe(t *testing.T) {
	e := newEnv(t)
	p := e.mustPreview("write_file", args{"path": "x.txt", "content": "ok\x1b[2J\x1b]0;title\x07 \u202egnp.exe\rhidden\n"})
	for _, bad := range []string{"\x1b", "\x07", "\u202e", "\r"} {
		if strings.Contains(p.Detail, bad) {
			t.Errorf("detail contains raw %q: %q", bad, p.Detail)
		}
	}
	contains(t, p.Detail, `\x1b[2J`)
	contains(t, p.Detail, "\\u202e")
	p = e.mustPreview("write_file", args{"path": "evil\nname\x1b.txt", "content": "x"})
	if strings.ContainsAny(p.Summary, "\n\x1b") {
		t.Errorf("summary not one safe line: %q", p.Summary)
	}
}

func TestEditBasics(t *testing.T) {
	e := newEnv(t)
	e.put("a.go", "package a\n\nfunc A() int {\n\treturn 1\n}\n")
	e.fail("edit_file", args{"path": "a.go", "old_string": "1", "new_string": "2"}, "call read_file on it first")
	e.ok("read_file", args{"path": "a.go"})

	a := args{"path": "a.go", "old_string": "return 1", "new_string": "return 2"}
	p := e.mustPreview("edit_file", a)
	if p.Summary != "edit a.go (+1 -1)" || p.Risk != tools.RiskWrite || p.SessionKey != "write" {
		t.Fatalf("preview %+v", p)
	}
	contains(t, p.Detail, "@@ -1,5 +1,5 @@\n package a\n \n func A() int {\n-\treturn 1\n+\treturn 2\n }\n")
	contains(t, e.ok("edit_file", a), "replaced 1 occurrence (+1 -1 lines)")
	if got := e.get("a.go"); got != "package a\n\nfunc A() int {\n\treturn 2\n}\n" {
		t.Fatalf("content %q", got)
	}
	// thane wrote the last version: a second edit needs no new read.
	e.ok("edit_file", args{"path": "a.go", "old_string": "A()", "new_string": "B()"})
	contains(t, e.get("a.go"), "func B() int")
}

func TestEditMatchRules(t *testing.T) {
	e := newEnv(t)
	e.put("m.txt", "x = 1\ny = 2\nx = 1\n    indented\n")
	e.ok("read_file", args{"path": "m.txt"})

	msg := e.fail("edit_file", args{"path": "m.txt", "old_string": "x = 1", "new_string": "x = 3"}, "occurs 2 times")
	contains(t, msg, "lines 1, 3")
	contains(t, msg, "replace_all")
	e.fail("edit_file", args{"path": "m.txt", "old_string": "z = 9", "new_string": "q"}, "not found")
	e.fail("edit_file", args{"path": "m.txt", "old_string": "indented  ", "new_string": "q"}, "whitespace")
	e.fail("edit_file", args{"path": "m.txt", "old_string": "y", "new_string": "y"}, "identical")
	e.fail("edit_file", args{"path": "m.txt", "old_string": "", "new_string": "y"}, "must not be empty")
	e.fail("edit_file", args{"path": "m.txt", "old_string": "y"}, "new_string is required")
	e.fail("edit_file", args{"path": "nope.txt", "old_string": "a", "new_string": "b"}, "does not exist")
	if e.get("m.txt") != "x = 1\ny = 2\nx = 1\n    indented\n" {
		t.Fatal("failed edits changed the file")
	}

	contains(t, e.ok("edit_file", args{"path": "m.txt", "old_string": "x = 1", "new_string": "x = 3", "replace_all": true}), "replaced 2 occurrences")
	if got := e.get("m.txt"); got != "x = 3\ny = 2\nx = 3\n    indented\n" {
		t.Fatalf("content %q", got)
	}
	// Deleting text with an empty new_string.
	e.ok("edit_file", args{"path": "m.txt", "old_string": "y = 2\n", "new_string": ""})
	if got := e.get("m.txt"); got != "x = 3\nx = 3\n    indented\n" {
		t.Fatalf("content %q", got)
	}
}

func TestEditCRLFAndThai(t *testing.T) {
	e := newEnv(t)
	e.put("w.txt", "first\r\nsecond\r\nthird\r\n")
	e.ok("read_file", args{"path": "w.txt"})
	e.ok("edit_file", args{"path": "w.txt", "old_string": "first\nsecond", "new_string": "uno\ndos\nextra"})
	if got := e.get("w.txt"); got != "uno\r\ndos\r\nextra\r\nthird\r\n" {
		t.Fatalf("CRLF not kept: %q", got)
	}
	// Mixed line endings are matched literally.
	e.put("mixed.txt", "a\r\nb\nc\n")
	e.ok("read_file", args{"path": "mixed.txt"})
	e.fail("edit_file", args{"path": "mixed.txt", "old_string": "a\nb", "new_string": "x"}, "line endings")
	e.ok("edit_file", args{"path": "mixed.txt", "old_string": "a\r\nb", "new_string": "x"})
	if got := e.get("mixed.txt"); got != "x\nc\n" {
		t.Fatalf("mixed: %q", got)
	}

	e.put("th.txt", "สวัสดีชาวโลก\nบรรทัดสอง\n")
	e.ok("read_file", args{"path": "th.txt"})
	p := e.mustPreview("edit_file", args{"path": "th.txt", "old_string": "ชาวโลก", "new_string": "ครับ"})
	contains(t, p.Detail, "-สวัสดีชาวโลก\n+สวัสดีครับ\n")
	e.ok("edit_file", args{"path": "th.txt", "old_string": "ชาวโลก", "new_string": "ครับ"})
	if got := e.get("th.txt"); got != "สวัสดีครับ\nบรรทัดสอง\n" {
		t.Fatalf("thai: %q", got)
	}
}

func TestEditRefusesBinary(t *testing.T) {
	e := newEnv(t)
	p := e.put("b.bin", "abc\x00def")
	fi, _ := os.Lstat(p)
	e.st.files.record(p, fi) // as if it had been read
	e.fail("edit_file", args{"path": "b.bin", "old_string": "abc", "new_string": "x"}, "binary")
	e.fail("write_file", args{"path": "b.bin", "content": "x"}, "binary")
}

// An unread secret must not answer "is this text in it?": every guess
// gets the same read-first error, found or not, and the user is never
// involved because Preview fails.
func TestEditNoOracleOnUnreadFiles(t *testing.T) {
	e := newEnv(t)
	e.put(".env", "API_KEY=sk-12345\n")
	hit := e.fail("edit_file", args{"path": ".env", "old_string": "API_KEY=sk-1", "new_string": "x"}, "read_file")
	miss := e.fail("edit_file", args{"path": ".env", "old_string": "API_KEY=zz", "new_string": "x"}, "read_file")
	if hit != miss {
		t.Fatalf("different answers: %q vs %q", hit, miss)
	}
	_, err1 := e.preview("edit_file", args{"path": ".env", "old_string": "API_KEY=sk-1", "new_string": "x"})
	_, err2 := e.preview("edit_file", args{"path": ".env", "old_string": "API_KEY=zz", "new_string": "x"})
	if err1 == nil || err2 == nil || err1.Error() != err2.Error() {
		t.Fatalf("preview answers differ: %v / %v", err1, err2)
	}
	// After an (approved, Sensitive) read, the edit is Sensitive too.
	e.ok("read_file", args{"path": ".env"})
	p := e.mustPreview("edit_file", args{"path": ".env", "old_string": "sk-12345", "new_string": "sk-new"})
	if !p.Sensitive {
		t.Fatal("edit of .env not sensitive")
	}
}

func TestWriteRespectsReadOnlyFiles(t *testing.T) {
	e := newEnv(t)
	p := e.put("locked.txt", "keep\n")
	if err := os.Chmod(p, 0o444); err != nil {
		t.Fatal(err)
	}
	e.ok("read_file", args{"path": "locked.txt"})
	e.fail("write_file", args{"path": "locked.txt", "content": "x\n"}, "read-only")
	e.fail("edit_file", args{"path": "locked.txt", "old_string": "keep", "new_string": "x"}, "read-only")
	if e.get("locked.txt") != "keep\n" {
		t.Fatal("read-only file was replaced")
	}
}
