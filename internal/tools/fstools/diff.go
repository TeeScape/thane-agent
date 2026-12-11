package fstools

// A small line-based unified diff for approval previews, using Myers'
// O(ND) shortest-edit-script algorithm on the part of the texts that
// differs (the common prefix and suffix are trimmed first).

import (
	"fmt"
	"strings"
)

const (
	diffContext = 3 // unchanged lines shown around each change
	// Myers' algorithm takes O((N+M)·D) time and, as written here, O(D²)
	// memory, where D is the number of inserted plus deleted lines. D is
	// capped at maxDiffEdits, and lower still for long inputs so that
	// (N+M)·D stays under diffWork. Beyond the cap, UnifiedDiff prints a
	// one-line summary instead of a diff.
	maxDiffEdits = 1000
	diffWork     = 50_000_000
)

type opKind byte

const (
	opEqual  opKind = ' '
	opDelete opKind = '-'
	opInsert opKind = '+'
)

// diffOp is one step of an edit script. a is the index of the line in the
// old text for equal/delete ops and, for inserts, the number of old lines
// before the insertion point; b is the same for the new text.
type diffOp struct {
	kind opKind
	a, b int
}

// diffResult is the comparison of two texts.
type diffResult struct {
	a, b     []string // lines, each keeping its "\n"
	ops      []diffOp // full edit script; nil when tooBig
	tooBig   bool
	pre, suf int // lengths of the common prefix and suffix, in lines
}

// UnifiedDiff returns a unified diff (3 lines of context) from old to new,
// with headers "--- a/name" and "+++ b/name", or "" when they are equal.
// For very large inputs it returns the headers and a one-line summary.
func UnifiedDiff(name, old, new string) string {
	return computeDiff(old, new).unified(name)
}

// DiffStat counts the lines added and removed going from old to new. For
// inputs too large to diff exactly (see UnifiedDiff) it returns the sizes of
// the differing middle regions, an upper bound.
func DiffStat(old, new string) (added, removed int) {
	return computeDiff(old, new).stat()
}

// splitLines splits s into lines that keep their "\n", so a last line
// without a newline differs from the same line with one.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func computeDiff(old, new string) diffResult {
	a, b := splitLines(old), splitLines(new)
	r := diffResult{a: a, b: b}
	for r.pre < len(a) && r.pre < len(b) && a[r.pre] == b[r.pre] {
		r.pre++
	}
	for r.suf < len(a)-r.pre && r.suf < len(b)-r.pre && a[len(a)-1-r.suf] == b[len(b)-1-r.suf] {
		r.suf++
	}
	midA, midB := a[r.pre:len(a)-r.suf], b[r.pre:len(b)-r.suf]
	maxD := maxDiffEdits
	if n := len(midA) + len(midB); n > 0 {
		maxD = min(maxD, diffWork/n)
	}
	mid, ok := myers(midA, midB, maxD)
	if !ok {
		r.tooBig = true
		return r
	}
	ops := make([]diffOp, 0, r.pre+len(mid)+r.suf)
	for i := 0; i < r.pre; i++ {
		ops = append(ops, diffOp{opEqual, i, i})
	}
	for _, op := range mid {
		ops = append(ops, diffOp{op.kind, op.a + r.pre, op.b + r.pre})
	}
	for i := r.suf; i > 0; i-- {
		ops = append(ops, diffOp{opEqual, len(a) - i, len(b) - i})
	}
	r.ops = ops
	return r
}

// myers returns a shortest edit script turning a into b, or ok=false when
// it needs more than maxD insertions plus deletions.
func myers(a, b []string, maxD int) (ops []diffOp, ok bool) {
	// Compare small integers instead of strings.
	ids := map[string]int{}
	intern := func(lines []string) []int {
		out := make([]int, len(lines))
		for i, l := range lines {
			id, seen := ids[l]
			if !seen {
				id = len(ids)
				ids[l] = id
			}
			out[i] = id
		}
		return out
	}
	x, y := intern(a), intern(b)
	n, m := len(x), len(y)
	if maxD > n+m {
		maxD = n + m
	}
	// v[off+k] is the furthest x reached on diagonal k (k = x - y).
	off := maxD + 1
	v := make([]int, 2*maxD+3)
	// trace[d] is a copy of v[-d-1 .. d+1] taken before step d; the
	// backtrack needs nothing else.
	var trace [][]int
	for d := 0; d <= maxD; d++ {
		trace = append(trace, append([]int(nil), v[off-d-1:off+d+2]...))
		for k := -d; k <= d; k += 2 {
			var px int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				px = v[off+k+1] // step down: insert b[py-1]
			} else {
				px = v[off+k-1] + 1 // step right: delete a[px-1]
			}
			py := px - k
			for px < n && py < m && x[px] == y[py] {
				px++
				py++
			}
			v[off+k] = px
			if px >= n && py >= m {
				return backtrack(trace, n, m), true
			}
		}
	}
	return nil, false
}

// backtrack walks the saved trace from (n, m) back to (0, 0).
func backtrack(trace [][]int, n, m int) []diffOp {
	var rev []diffOp
	x, y := n, m
	for d := len(trace) - 1; d >= 0; d-- {
		v := trace[d] // v[k+d+1] holds the value for diagonal k
		k := x - y
		pk := k - 1
		if k == -d || (k != d && v[k-1+d+1] < v[k+1+d+1]) {
			pk = k + 1
		}
		px := v[pk+d+1]
		py := px - pk
		for x > px && y > py {
			rev = append(rev, diffOp{opEqual, x - 1, y - 1})
			x--
			y--
		}
		if d > 0 {
			if x == px {
				rev = append(rev, diffOp{opInsert, x, y - 1})
			} else {
				rev = append(rev, diffOp{opDelete, x - 1, y})
			}
		}
		x, y = px, py
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func (r diffResult) stat() (added, removed int) {
	if r.tooBig {
		return len(r.b) - r.pre - r.suf, len(r.a) - r.pre - r.suf
	}
	for _, op := range r.ops {
		switch op.kind {
		case opInsert:
			added++
		case opDelete:
			removed++
		}
	}
	return added, removed
}

func (r diffResult) unified(name string) string {
	header := fmt.Sprintf("--- a/%s\n+++ b/%s\n", name, name)
	if r.tooBig {
		return header + fmt.Sprintf("[diff too large to show: %d lines replaced by %d lines, starting at line %d]\n",
			len(r.a)-r.pre-r.suf, len(r.b)-r.pre-r.suf, r.pre+1)
	}
	var out strings.Builder
	ops := r.ops
	for i := 0; i < len(ops); {
		if ops[i].kind == opEqual {
			i++
			continue
		}
		// ops[i] starts a hunk. Extend it over changes separated by at most
		// 2*diffContext unchanged lines, then add trailing context.
		start := max(i-diffContext, 0)
		end := i
		for {
			for end < len(ops) && ops[end].kind != opEqual {
				end++
			}
			j := end
			for j < len(ops) && ops[j].kind == opEqual {
				j++
			}
			if j < len(ops) && j-end <= 2*diffContext {
				end = j // the next change is close: same hunk
				continue
			}
			end = min(end+diffContext, j)
			break
		}
		r.writeHunk(&out, ops[start:end])
		i = end
	}
	if out.Len() == 0 {
		return ""
	}
	return header + out.String()
}

func (r diffResult) writeHunk(out *strings.Builder, h []diffOp) {
	oldN, newN := 0, 0
	for _, op := range h {
		if op.kind != opInsert {
			oldN++
		}
		if op.kind != opDelete {
			newN++
		}
	}
	fmt.Fprintf(out, "@@ -%s +%s @@\n", hunkRange(h[0].a, oldN), hunkRange(h[0].b, newN))
	for _, op := range h {
		var line string
		if op.kind == opInsert {
			line = r.b[op.b]
		} else {
			line = r.a[op.a]
		}
		out.WriteByte(byte(op.kind))
		out.WriteString(strings.TrimSuffix(line, "\n"))
		out.WriteByte('\n')
		if !strings.HasSuffix(line, "\n") {
			out.WriteString("\\ No newline at end of file\n")
		}
	}
}

// hunkRange formats a hunk range like GNU diff: "start,count" with a 1-based
// start, ",1" omitted, and an empty range named by the line before it.
func hunkRange(before, n int) string {
	switch n {
	case 0:
		return fmt.Sprintf("%d,0", before)
	case 1:
		return fmt.Sprintf("%d", before+1)
	}
	return fmt.Sprintf("%d,%d", before+1, n)
}
