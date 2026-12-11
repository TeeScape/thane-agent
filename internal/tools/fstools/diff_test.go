package fstools

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
)

func TestUnifiedDiffSmallCases(t *testing.T) {
	tests := []struct {
		name, old, new, want string
	}{
		{"equal", "a\nb\n", "a\nb\n", ""},
		{"both empty", "", "", ""},
		{"change middle", "1\n2\n3\n4\n5\n6\n7\n8\n9\n", "1\n2\n3\n4\nX\n6\n7\n8\n9\n",
			"--- a/f\n+++ b/f\n@@ -2,7 +2,7 @@\n 2\n 3\n 4\n-5\n+X\n 6\n 7\n 8\n"},
		{"single line", "a\n", "b\n", "--- a/f\n+++ b/f\n@@ -1 +1 @@\n-a\n+b\n"},
		{"create", "", "x\ny\n", "--- a/f\n+++ b/f\n@@ -0,0 +1,2 @@\n+x\n+y\n"},
		{"delete all", "x\ny\n", "", "--- a/f\n+++ b/f\n@@ -1,2 +0,0 @@\n-x\n-y\n"},
		{"insert at top", "a\nb\n", "new\na\nb\n", "--- a/f\n+++ b/f\n@@ -1,2 +1,3 @@\n+new\n a\n b\n"},
		{"append", "a\nb\n", "a\nb\nc\n", "--- a/f\n+++ b/f\n@@ -1,2 +1,3 @@\n a\n b\n+c\n"},
		{"no newline at end, changed", "a\nb", "a\nc", "--- a/f\n+++ b/f\n@@ -1,2 +1,2 @@\n a\n-b\n\\ No newline at end of file\n+c\n\\ No newline at end of file\n"},
		{"newline added at end", "a", "a\n", "--- a/f\n+++ b/f\n@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+a\n"},
		{"thai", "สวัสดี\nโลก\n", "สวัสดี\nชาวโลก\n", "--- a/f\n+++ b/f\n@@ -1,2 +1,2 @@\n สวัสดี\n-โลก\n+ชาวโลก\n"},
		{"two hunks", lines(1, 20), strings.Replace(strings.Replace(lines(1, 20), "2\n", "two\n", 1), "19\n", "nineteen\n", 1),
			"--- a/f\n+++ b/f\n@@ -1,5 +1,5 @@\n 1\n-2\n+two\n 3\n 4\n 5\n@@ -16,5 +16,5 @@\n 16\n 17\n 18\n-19\n+nineteen\n 20\n"},
		{"close changes merge", lines(1, 10), strings.Replace(strings.Replace(lines(1, 10), "2\n", "B\n", 1), "8\n", "H\n", 1),
			"--- a/f\n+++ b/f\n@@ -1,10 +1,10 @@\n 1\n-2\n+B\n 3\n 4\n 5\n 6\n 7\n-8\n+H\n 9\n 10\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := UnifiedDiff("f", tt.old, tt.new)
			if got != tt.want {
				t.Errorf("UnifiedDiff:\n--- got ---\n%s--- want ---\n%s", got, tt.want)
			}
			if tt.want != "" {
				if patched := applyPatch(t, tt.old, got); patched != tt.new {
					t.Errorf("patch does not reproduce new: %q", patched)
				}
			}
		})
	}
}

// lines returns "from\n...to\n".
func lines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		b.WriteString(strconv.Itoa(i) + "\n")
	}
	return b.String()
}

func TestDiffStat(t *testing.T) {
	tests := []struct {
		old, new       string
		added, removed int
	}{
		{"a\nb\n", "a\nb\n", 0, 0},
		{"", "a\nb\n", 2, 0},
		{"a\nb\n", "", 0, 2},
		{"a\nb\nc\n", "a\nx\nc\n", 1, 1},
		{"a\nb\nc\n", "a\nc\n", 0, 1},
		{"a", "a\n", 1, 1},
	}
	for _, tt := range tests {
		a, r := DiffStat(tt.old, tt.new)
		if a != tt.added || r != tt.removed {
			t.Errorf("DiffStat(%q, %q) = +%d -%d, want +%d -%d", tt.old, tt.new, a, r, tt.added, tt.removed)
		}
	}
}

// TestDiffRandom checks on random inputs that the edit script is valid,
// minimal (compared with an LCS computed by dynamic programming) and that
// the printed diff, applied as a patch, turns old into new.
func TestDiffRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	gen := func() string {
		n := rng.Intn(25)
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(string(rune('a' + rng.Intn(4))))
			if i < n-1 || rng.Intn(3) > 0 {
				b.WriteByte('\n')
			}
		}
		return b.String()
	}
	for i := 0; i < 2000; i++ {
		old, new := gen(), gen()
		d := computeDiff(old, new)
		if d.tooBig {
			t.Fatalf("unexpected fallback for small input")
		}
		// The script must reproduce both texts.
		var ra, rb strings.Builder
		for _, op := range d.ops {
			switch op.kind {
			case opEqual:
				if d.a[op.a] != d.b[op.b] {
					t.Fatalf("equal op on different lines")
				}
				ra.WriteString(d.a[op.a])
				rb.WriteString(d.b[op.b])
			case opDelete:
				ra.WriteString(d.a[op.a])
			case opInsert:
				rb.WriteString(d.b[op.b])
			}
		}
		if ra.String() != old || rb.String() != new {
			t.Fatalf("script does not reproduce inputs\nold=%q new=%q", old, new)
		}
		added, removed := d.stat()
		if want := len(d.a) + len(d.b) - 2*lcs(d.a, d.b); added+removed != want {
			t.Fatalf("not minimal: %d edits, want %d (old=%q new=%q)", added+removed, want, old, new)
		}
		if diff := UnifiedDiff("f", old, new); diff != "" {
			if got := applyPatch(t, old, diff); got != new {
				t.Fatalf("patch mismatch\nold=%q\nnew=%q\ngot=%q\ndiff:\n%s", old, new, got, diff)
			}
		} else if old != new {
			t.Fatalf("empty diff for different inputs %q %q", old, new)
		}
	}
}

func lcs(a, b []string) int {
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	return dp[0][0]
}

// applyPatch applies a unified diff produced by UnifiedDiff to old.
func applyPatch(t *testing.T, old, diff string) string {
	t.Helper()
	a := splitLines(old)
	dl := strings.SplitAfter(diff, "\n")
	if len(dl) < 3 || !strings.HasPrefix(dl[0], "--- ") || !strings.HasPrefix(dl[1], "+++ ") {
		t.Fatalf("bad headers:\n%s", diff)
	}
	var out []string
	pos := 0
	last := byte(0)
	for _, l := range dl[2:] {
		if l == "" {
			continue
		}
		body := strings.TrimSuffix(l[1:], "\n")
		switch l[0] {
		case '@':
			var ostart, on int
			if _, err := fmt.Sscanf(l, "@@ -%d,%d", &ostart, &on); err != nil {
				on = 1
				if _, err := fmt.Sscanf(l, "@@ -%d", &ostart); err != nil {
					t.Fatalf("bad hunk header %q", l)
				}
			}
			start := ostart - 1
			if on == 0 {
				start = ostart
			}
			out = append(out, a[pos:start]...)
			pos = start
		case ' ', '-':
			if strings.TrimSuffix(a[pos], "\n") != body {
				t.Fatalf("context mismatch at old line %d: %q vs %q", pos+1, a[pos], body)
			}
			if l[0] == ' ' {
				out = append(out, a[pos])
			}
			pos++
		case '+':
			out = append(out, body+"\n")
		case '\\':
			if last != '-' {
				out[len(out)-1] = strings.TrimSuffix(out[len(out)-1], "\n")
			}
		default:
			t.Fatalf("bad diff line %q", l)
		}
		last = l[0]
	}
	out = append(out, a[pos:]...)
	return strings.Join(out, "")
}

func TestDiffTooLarge(t *testing.T) {
	var a, b strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&a, "old %d\n", i)
		fmt.Fprintf(&b, "new %d\n", i)
	}
	old := "same\n" + a.String() + "tail\n"
	new := "same\n" + b.String() + "tail\n"
	got := UnifiedDiff("big.txt", old, new)
	want := "--- a/big.txt\n+++ b/big.txt\n[diff too large to show: 3000 lines replaced by 3000 lines, starting at line 2]\n"
	if got != want {
		t.Fatalf("got %q", got)
	}
	if added, removed := DiffStat(old, new); added != 3000 || removed != 3000 {
		t.Fatalf("DiffStat = +%d -%d", added, removed)
	}
}

func TestDiffLargeFileSmallEdit(t *testing.T) {
	// A big file with a few scattered edits is still diffed exactly.
	var a strings.Builder
	for i := 0; i < 40000; i++ {
		fmt.Fprintf(&a, "line %d\n", i)
	}
	old := a.String()
	new := strings.Replace(strings.Replace(old, "line 100\n", "changed 100\n", 1), "line 39000\n", "changed 39000\n", 1)
	diff := UnifiedDiff("f", old, new)
	if strings.Contains(diff, "too large") {
		t.Fatal("unexpected fallback")
	}
	if added, removed := DiffStat(old, new); added != 2 || removed != 2 {
		t.Fatalf("DiffStat = +%d -%d", added, removed)
	}
	if got := applyPatch(t, old, diff); got != new {
		t.Fatal("patch mismatch")
	}
}
