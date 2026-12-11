package fstools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// genLines joins n generated lines.
func genLines(n int, format string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, format+"\n", i)
	}
	return b.String()
}

// A .gitignore over the limits is not applied at all (fail open) and the
// result says so; one within them is applied as before.
func TestParseIgnoreLimits(t *testing.T) {
	ctx := context.Background()
	long := strings.Repeat("x", maxIgnoreLine-1)
	for name, text := range map[string]string{
		"too many rules":      "*.log\n" + genLines(maxIgnoreRules, "r%05d"),
		"too many negations":  "*.log\n" + genLines(maxIgnoreNegations+1, "!n%05d"),
		"line too long":       "*.log\n" + long + "yz\n",
		"rule bytes in total": "*.log\n" + genLines(maxIgnoreRuleBytes/199+1, long[:195]+"%04d"),
		"except work":         genLines(maxIgnoreRules-1, "rule-%010d") + genLines(maxIgnoreNegations, "!"+long[:60]+"%04d"),
	} {
		rules, note, err := parseIgnore(ctx, text)
		if err != nil || rules != nil || !strings.Contains(note, "not applied") {
			t.Errorf("%s: rules=%d note=%q err=%v", name, len(rules), note, err)
		}
	}
	// Right at the limits it is still applied: 1000 rules (one of them a
	// line of maxIgnoreLine bytes) and 100 "!" lines that except none.
	text := "*.log\n" + genLines(maxIgnoreRules-2, "r%05d") + genLines(maxIgnoreNegations, "!n%05d") + long + "z\n"
	rules, note, err := parseIgnore(ctx, text)
	if err != nil || note != "" || len(rules) != maxIgnoreRules {
		t.Errorf("at the limits: rules=%d note=%q err=%v", len(rules), note, err)
	}
}

// The reviewer's hostile .gitignore (1 MiB of rules and "!" lines) used to
// take minutes per call; now it is refused at once and the walk goes on.
func TestHostileGitignoreIsFast(t *testing.T) {
	e := newEnv(t)
	var b strings.Builder
	for i := 0; b.Len() < 1<<20-32; i++ {
		fmt.Fprintf(&b, "r%05d\n!n%05d\n", i, i)
	}
	e.put(".gitignore", b.String())
	e.put("a.log", "x\n")
	done := make(chan string, 1)
	go func() { done <- e.ok("list_dir", args{}) }()
	select {
	case got := <-done:
		contains(t, got, "a.log")
		contains(t, got, "the root .gitignore was not applied")
	case <-time.After(10 * time.Second):
		t.Fatal("list_dir with a hostile .gitignore did not finish")
	}
}

func TestGitignoreTooComplexFailsOpen(t *testing.T) {
	e := newEnv(t)
	e.put(".gitignore", "*.log\n"+genLines(maxIgnoreRules, "r%05d"))
	e.put("a.log", "needle\n")
	got := e.ok("glob", args{"pattern": "*.log"})
	contains(t, got, "a.log")
	contains(t, got, "the root .gitignore was not applied because it has more than 1000 rules")
	contains(t, e.ok("grep", args{"pattern": "needle"}), "the root .gitignore was not applied")
	contains(t, e.ok("list_dir", args{}), "the root .gitignore was not applied")
	// Nothing is said when the file is fine.
	e.put(".gitignore", "*.log\n")
	e.touchLater(".gitignore")
	got = e.ok("glob", args{"pattern": "*.log"})
	notContains(t, got, "a.log")
	notContains(t, got, "not applied")
}

// The parsed rules are reused while the file is unchanged and re-read when
// it changes.
func TestGitignoreCache(t *testing.T) {
	e := newEnv(t)
	e.put(".gitignore", "*.log\n")
	e.put("a.log", "x")
	e.put("b.tmp", "x")
	ctx := context.Background()
	r1, _, err := e.st.ignore.load(ctx, e.root)
	if err != nil || len(r1) != 1 {
		t.Fatalf("load: %v %v", r1, err)
	}
	r2, _, _ := e.st.ignore.load(ctx, e.root)
	if &r1[0] != &r2[0] {
		t.Error("unchanged .gitignore parsed again")
	}
	e.put(".gitignore", "*.tmp\n")
	e.touchLater(".gitignore")
	got := outputLines(e.ok("glob", args{"pattern": "*"}))
	if !reflect.DeepEqual(got, []string{".gitignore", "a.log"}) {
		t.Fatalf("after the change: %q", got)
	}
	// Removing the file removes the rules.
	if err := os.Remove(filepath.Join(e.root, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	got = outputLines(e.ok("glob", args{"pattern": "*"}))
	if !reflect.DeepEqual(got, []string{"a.log", "b.tmp"}) {
		t.Fatalf("after removal: %q", got)
	}
}

// Parsing honours cancellation, and a walker with a cancelled context says
// so even before it reads a directory.
func TestGitignoreCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := parseIgnore(ctx, "*.log\n!keep.log\n"); !errors.Is(err, context.Canceled) {
		t.Fatalf("parseIgnore with a cancelled ctx: %v", err)
	}
	e := newEnv(t)
	e.put(".gitignore", "*.log\n")
	for name, a := range map[string]args{
		"list_dir": {},
		"glob":     {"pattern": "**/*"},
		"grep":     {"pattern": "x"},
	} {
		r := e.tools[name].Run(ctx, js(a))
		if !r.IsError || !strings.Contains(r.Output, "cancelled") {
			t.Errorf("%s with cancelled ctx: %+v", name, r)
		}
	}
	// A cancelled parse is not cached as "no rules".
	e.put("a.log", "x")
	notContains(t, e.ok("glob", args{"pattern": "*"}), "a.log")
}

// Matching that takes too long within one call drops the rules for the
// rest of it, with a note, instead of stalling the walk.
func TestGitignoreMatchBudget(t *testing.T) {
	e := newEnv(t)
	e.put(".gitignore", "*.log\n")
	e.put("a.log", "x")
	e.put("b.txt", "x")
	defer func(b, per time.Duration) { ignoreMatchBudget, ignoreMatchPerEntry = b, per }(ignoreMatchBudget, ignoreMatchPerEntry)
	ignoreMatchBudget, ignoreMatchPerEntry = -1, 0 // spent after the first entry
	got := e.ok("glob", args{"pattern": "*"})
	contains(t, got, "a.log")
	contains(t, got, "not applied to all entries because matching its rules took too long")
	contains(t, e.ok("grep", args{"pattern": "x"}), "took too long")
	contains(t, e.ok("list_dir", args{}), "took too long")
	// The cached rules are untouched: with the normal budget they apply.
	ignoreMatchBudget, ignoreMatchPerEntry = time.Second, 500*time.Microsecond
	got = e.ok("glob", args{"pattern": "*"})
	notContains(t, got, "a.log")
	notContains(t, got, "took too long")
}
