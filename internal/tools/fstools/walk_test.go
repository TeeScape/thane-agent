package fstools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// outputLines returns the non-note lines of a tool output.
func outputLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if l != "" && !strings.HasPrefix(l, "[") {
			out = append(out, l)
		}
	}
	return out
}

func TestListDir(t *testing.T) {
	e := newEnv(t)
	e.put("b.txt", "abc")
	e.put("a.go", strings.Repeat("x", 2048))
	e.put(".env", "K=1")
	e.put(".git/config", "x")
	e.put("node_modules/m/index.js", "x")
	e.put("src/main.go", "x")
	e.symlink("a.go", "ln")

	got := e.ok("list_dir", args{})
	want := []string{"a.go  (2.0 KiB)", "b.txt  (3 B)", "ln@", "src/"}
	if l := outputLines(got); !reflect.DeepEqual(l, want) {
		t.Fatalf("list = %q\nfull output:\n%s", l, got)
	}
	contains(t, got, "2 entries skipped by ignore rules")
	contains(t, got, "1 entry that may hold secrets not shown")

	p := e.mustPreview("list_dir", args{"path": "src"})
	if p.Summary != "list src" || p.Sensitive {
		t.Fatalf("preview %+v", p)
	}
	if got := outputLines(e.ok("list_dir", args{"path": "src"})); !reflect.DeepEqual(got, []string{"main.go  (1 B)"}) {
		t.Fatalf("src = %q", got)
	}
	// An ignored directory can still be listed when named.
	if got := outputLines(e.ok("list_dir", args{"path": "node_modules"})); !reflect.DeepEqual(got, []string{"m/"}) {
		t.Fatalf("node_modules = %q", got)
	}
	os.Mkdir(filepath.Join(e.root, "empty"), 0o755)
	contains(t, e.ok("list_dir", args{"path": "empty"}), "(no entries)")
	e.fail("list_dir", args{"path": "b.txt"}, "not a directory")
	e.fail("list_dir", args{"path": ".."}, "outside")
	e.fail("list_dir", args{"path": "/"}, "outside")
}

func TestListDirSensitiveDir(t *testing.T) {
	e := newEnv(t)
	e.put(".aws/config", "region")
	e.put(".aws/credentials", "secret")
	p := e.mustPreview("list_dir", args{"path": ".aws"})
	if !p.Sensitive {
		t.Fatal("listing .aws should be sensitive")
	}
	got := e.ok("list_dir", args{"path": ".aws"})
	if l := outputLines(got); !reflect.DeepEqual(l, []string{"config  (6 B)"}) {
		t.Fatalf("got %q", l)
	}
	contains(t, got, "1 entry that may hold secrets")
}

func TestListDirCap(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 600; i++ {
		e.put(fmt.Sprintf("d/f%03d.txt", i), "")
	}
	got := e.ok("list_dir", args{"path": "d"})
	if n := len(outputLines(got)); n != maxListEntries {
		t.Fatalf("%d entries listed", n)
	}
	contains(t, got, "showing 500 of 600 entries")
}

func TestGitignore(t *testing.T) {
	e := newEnv(t)
	e.put(".gitignore", "# comment\n*.log\nbuild/\n/out\ndocs/gen\n**/tmp\n\n[bad\n")
	for _, f := range []string{
		"a.log", "sub/b.log", // *.log anywhere
		"build/x.go", "sub/build/y.go", // dir-only, any depth
		"out/z.go",                 // anchored
		"docs/gen/q.go",            // anchored with a slash
		"tmp/t.go", "sub/tmp/t.go", // **/tmp
	} {
		e.put(f, "ignored\n")
	}
	for _, f := range []string{"main.go", "x/build", "sub/out/w.go", "docs/other.go", "sub/docs/gen/k.go"} {
		e.put(f, "kept\n")
	}
	got := outputLines(e.ok("glob", args{"pattern": "**/*"}))
	want := []string{".gitignore", "docs/other.go", "main.go", "sub/docs/gen/k.go", "sub/out/w.go", "x/build"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("glob = %q, want %q", got, want)
	}
	grep := e.ok("grep", args{"pattern": "ignored"})
	contains(t, grep, "No matches")
	// Naming an ignored path directly still works.
	contains(t, e.ok("grep", args{"pattern": "ignored", "path": "build"}), "build/x.go:1: ignored")
	contains(t, e.ok("read_file", args{"path": "a.log"}), "ignored")
}

// Rules that a "!" line makes an exception to are dropped rather than
// hiding files git keeps.
func TestGitignoreNegation(t *testing.T) {
	e := newEnv(t)
	e.put(".gitignore", "*\n!*.go\n!*/\n")
	e.put("main.go", "x")
	e.put("pkg/util.go", "x")
	got := outputLines(e.ok("glob", args{"pattern": "**/*.go"}))
	if !reflect.DeepEqual(got, []string{"main.go", "pkg/util.go"}) {
		t.Fatalf("glob = %q", got)
	}

	e2 := newEnv(t)
	e2.put(".gitignore", "*.log\n!keep.log\ndist/\n")
	e2.put("keep.log", "x")
	e2.put("other.log", "x")
	e2.put("dist/app.js", "x")
	got = outputLines(e2.ok("glob", args{"pattern": "**/*"}))
	if !reflect.DeepEqual(got, []string{".gitignore", "keep.log", "other.log"}) {
		t.Fatalf("glob = %q", got)
	}
}

func TestGlob(t *testing.T) {
	e := newEnv(t)
	for _, f := range []string{"main.go", "README.md", "src/a.go", "src/b.txt", "src/deep/c.go", "src/deep/d.ts", "src/deep/e.tsx", "web/x.ts"} {
		e.put(f, "x")
	}
	cases := []struct {
		pattern, path string
		want          []string
	}{
		{"*.go", "", []string{"main.go"}},
		{"**/*.go", "", []string{"main.go", "src/a.go", "src/deep/c.go"}},
		{"src/**/*.{ts,tsx}", "", []string{"src/deep/d.ts", "src/deep/e.tsx"}},
		{"**/*.ts", "src", []string{"src/deep/d.ts"}},
		{"*", "src", []string{"src/a.go", "src/b.txt"}},
		{"./src/*.go", "", []string{"src/a.go"}},
		{"**/deep/*", "", []string{"src/deep/c.go", "src/deep/d.ts", "src/deep/e.tsx"}},
		{"nothing.*", "", nil},
	}
	for _, c := range cases {
		a := args{"pattern": c.pattern}
		if c.path != "" {
			a["path"] = c.path
		}
		got := outputLines(e.ok("glob", a))
		if c.want == nil {
			if len(got) != 1 || got[0] != "No files found." {
				t.Errorf("%s: got %q", c.pattern, got)
			}
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("glob %q in %q = %q, want %q", c.pattern, c.path, got, c.want)
		}
	}
	e.fail("glob", args{"pattern": "/etc/*"}, "relative")
	e.fail("glob", args{"pattern": "../*"}, "..")
	e.fail("glob", args{"pattern": "[abc"}, "malformed")
	e.fail("glob", args{"pattern": ""}, "required")
	e.fail("glob", args{"pattern": "*", "path": ".."}, "outside")
	p := e.mustPreview("glob", args{"pattern": "**/*.go", "path": "src"})
	if p.Summary != "glob **/*.go in src" {
		t.Errorf("summary %q", p.Summary)
	}
}

func TestGlobCapAndSecrets(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 520; i++ {
		e.put(fmt.Sprintf("many/f%03d.txt", i), "")
	}
	got := e.ok("glob", args{"pattern": "many/*.txt"})
	if n := len(outputLines(got)); n != maxGlobResults {
		t.Fatalf("%d results", n)
	}
	contains(t, got, "stopped at 500 results")

	e.put(".env", "K=1")
	e.put("conf/.env.production", "K=2")
	e.put(".env.example", "K=")
	e.put("keys/id_ed25519", "k")
	got = e.ok("glob", args{"pattern": "**/.env*"})
	if l := outputLines(got); !reflect.DeepEqual(l, []string{".env.example"}) {
		t.Fatalf("got %q", l)
	}
	contains(t, got, "2 entries that may hold secrets not shown")
	// Unrelated secrets are not mentioned.
	notContains(t, e.ok("glob", args{"pattern": "many/f000.txt"}), "secrets")
}

func TestWalkersDoNotFollowSymlinks(t *testing.T) {
	e := newEnv(t)
	out := outsideDir(t)
	os.WriteFile(filepath.Join(out, "secret.go"), []byte("package secret // NEEDLE\n"), 0o644)
	e.put("src/a.go", "package a // NEEDLE\n")
	e.symlink(out, "outlink")                                // dir outside
	e.symlink(filepath.Join(e.root, "src"), "alias")         // dir inside
	e.symlink(filepath.Join(out, "secret.go"), "leak.go")    // file outside
	e.symlink(filepath.Join(e.root, "src/a.go"), "inner.go") // file inside

	got := outputLines(e.ok("glob", args{"pattern": "**/*.go"}))
	// Links to files are listed by name (reading them goes through Resolve);
	// linked directories are never entered.
	if want := []string{"inner.go", "leak.go", "src/a.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("glob = %q, want %q", got, want)
	}
	grep := e.ok("grep", args{"pattern": "NEEDLE"})
	if l := outputLines(grep); !reflect.DeepEqual(l, []string{"src/a.go:1: package a // NEEDLE"}) {
		t.Fatalf("grep = %q", l)
	}
	e.fail("read_file", args{"path": "leak.go"}, "outside")
	e.fail("grep", args{"pattern": "NEEDLE", "path": "leak.go"}, "outside")
	e.fail("grep", args{"pattern": "NEEDLE", "path": "outlink"}, "outside")
	e.fail("list_dir", args{"path": "outlink"}, "outside")
	e.fail("glob", args{"pattern": "*", "path": "outlink"}, "outside")
}

func TestGrep(t *testing.T) {
	e := newEnv(t)
	e.put("a.go", "package a\n\nfunc Hello() {}\nfunc hello2() {}\n")
	e.put("b.txt", "Hello from text\r\n")
	e.put("c.md", "nothing\n")
	e.put("th.txt", "บรรทัดแรก\nสวัสดีชาวโลก\n")
	e.put("bin.dat", "Hello\x00binary")
	e.put("long.txt", "Hello "+strings.Repeat("z", 1000)+"\n")

	got := outputLines(e.ok("grep", args{"pattern": "Hello", "include": "*.{go,txt}"}))
	want := []string{"a.go:3: func Hello() {}", "b.txt:1: Hello from text", "long.txt:1: Hello " + strings.Repeat("z", 294) + " …"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("grep = %q", got)
	}
	got = outputLines(e.ok("grep", args{"pattern": "hello", "ignore_case": true, "include": "*.go"}))
	if !reflect.DeepEqual(got, []string{"a.go:3: func Hello() {}", "a.go:4: func hello2() {}"}) {
		t.Fatalf("ignore_case = %q", got)
	}
	got = outputLines(e.ok("grep", args{"pattern": "สวัสดี"}))
	if !reflect.DeepEqual(got, []string{"th.txt:2: สวัสดีชาวโลก"}) {
		t.Fatalf("thai = %q", got)
	}
	// Single file named directly; binary skipped.
	got = outputLines(e.ok("grep", args{"pattern": `^func \w+\(`, "path": "a.go"}))
	if len(got) != 2 {
		t.Fatalf("file grep = %q", got)
	}
	contains(t, e.ok("grep", args{"pattern": "Hello", "path": "bin.dat"}), "binary")
	notContains(t, e.ok("grep", args{"pattern": "binary"}), "bin.dat")

	out := e.ok("grep", args{"pattern": "func", "max_results": 1})
	if len(outputLines(out)) != 1 {
		t.Fatalf("max_results ignored: %s", out)
	}
	contains(t, out, "stopped after 1 matches")
	contains(t, e.ok("grep", args{"pattern": "zzzz-not-there"}), "No matches found.")

	e.fail("grep", args{"pattern": "(unclosed"}, "invalid regular expression")
	e.fail("grep", args{"pattern": "(?<=x)y"}, "invalid regular expression")
	e.fail("grep", args{"pattern": ""}, "required")
	e.fail("grep", args{"pattern": "x", "path": "../"}, "outside")
	e.fail("grep", args{"pattern": "x", "include": "[z"}, "include")
	p := e.mustPreview("grep", args{"pattern": "Hello", "path": ".", "include": "*.go"})
	if p.Summary != "grep Hello in . (*.go)" || p.Sensitive {
		t.Errorf("preview %+v", p)
	}
}

func TestGrepSecrets(t *testing.T) {
	e := newEnv(t)
	e.put(".env", "TOKEN=abc123\n")
	e.put(".ssh/id_rsa", "TOKEN=key\n")
	e.put("app.go", "// TOKEN= is read from env\n")

	got := e.ok("grep", args{"pattern": "TOKEN="})
	if l := outputLines(got); !reflect.DeepEqual(l, []string{"app.go:1: // TOKEN= is read from env"}) {
		t.Fatalf("grep = %q", l)
	}
	notContains(t, got, "abc123")
	contains(t, got, "may hold secrets")

	// Naming the file directly works, and the preview is Sensitive.
	p := e.mustPreview("grep", args{"pattern": "TOKEN", "path": ".env"})
	if !p.Sensitive || !strings.HasPrefix(p.Summary, "SECRETS: ") {
		t.Fatalf("preview %+v", p)
	}
	contains(t, e.ok("grep", args{"pattern": "TOKEN", "path": ".env"}), ".env:1: TOKEN=abc123")
}

func TestGlobPatterns(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"*.go", "a.go", true},
		{"*.go", "x/a.go", false},
		{"**/*.go", "a.go", true},
		{"**/*.go", "x/y/a.go", true},
		{"**", "x/y", true},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/y/c", false},
		{"a/**/**/b", "a/b", true},
		{"a/*/b", "a/x/y/b", false},
		{"?.go", "ab.go", false},
	}
	for _, c := range cases {
		g, err := compileGlob(c.pat)
		if err != nil {
			t.Fatal(err)
		}
		if got := g.match(strings.Split(c.path, "/")); got != c.want {
			t.Errorf("match(%q, %q) = %v", c.pat, c.path, got)
		}
	}
	g, _ := compileGlob("src/*/x.go")
	if !g.canDescend([]string{"src"}) || !g.canDescend([]string{"src", "a"}) || g.canDescend([]string{"web"}) || g.canDescend([]string{"src", "a", "b"}) {
		t.Error("canDescend wrong")
	}
}

func TestExpandBraces(t *testing.T) {
	cases := map[string][]string{
		"*.go":                                 {"*.go"},
		"*.{ts,tsx}":                           {"*.ts", "*.tsx"},
		"{a,b}/{c,d}":                          {"a/c", "a/d", "b/c", "b/d"},
		"x{}":                                  {"x"},
		"no{close":                             {"no{close"},
		"{a,b,c,d,e,f,g,h}{1,2,3,4,5,6,7,8,9}": nil, // over 64: left unexpanded after the first step
	}
	for in, want := range cases {
		got := expandBraces(in)
		if want == nil {
			if len(got) > 64 {
				t.Errorf("%q expanded to %d patterns", in, len(got))
			}
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("expandBraces(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCancelledContext(t *testing.T) {
	e := newEnv(t)
	e.put("a.txt", "x\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, a := range map[string]args{
		"read_file":  {"path": "a.txt"},
		"write_file": {"path": "b.txt", "content": "x"},
		"list_dir":   {},
		"glob":       {"pattern": "**/*"},
		"grep":       {"pattern": "x"},
	} {
		r := e.tools[name].Run(ctx, js(a))
		if !r.IsError || !strings.Contains(r.Output, "cancelled") {
			t.Errorf("%s with cancelled ctx: %+v", name, r)
		}
	}
	if e.exists("b.txt") {
		t.Fatal("write ran after cancel")
	}
}

func TestGlobOutputBudget(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("d", 100)
	for i := 0; i < 400; i++ {
		e.put(fmt.Sprintf("%s/%s/f%03d.txt", long, long, i), "")
	}
	got := e.ok("glob", args{"pattern": "**/*.txt"})
	if len(got) > tools.MaxOutput {
		t.Fatalf("glob output is %d bytes", len(got))
	}
	contains(t, got, "output size limit reached")
}
