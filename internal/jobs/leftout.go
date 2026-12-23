package jobs

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxLeftOut bounds the lines a report lists as not cited.
const maxLeftOut = 20

// leftOut returns the lines of material that hold a number (a date, an
// amount, a time) and that no citation in answer points at. checkCitations
// finds what a model got wrong; this finds what it may have skipped, which
// a small model does without saying so.
//
// It is a hint, not a verdict: the user may have asked for only some of the
// lines, and a line counts as cited when any part of it was.
func leftOut(answer, material string) []string {
	type entry struct{ text, norm string }
	var lines []entry
	seen := map[string]bool{}
	for _, l := range strings.Split(material, "\n") {
		n := normalizeText(l)
		if seen[n] || !numberRE.MatchString(n) || ownMarker(l) {
			continue
		}
		seen[n] = true
		lines = append(lines, entry{oneLine(l, 200), n})
	}
	cited := make([]bool, len(lines))
	// cite marks the line a quote comes from. When several lines hold the
	// same words, each citation accounts for one of them, so that citing
	// "500 baht" once does not hide a second line with 500 baht.
	cite := func(q string) bool {
		again := false
		for i, l := range lines {
			if !found(q, l.norm) {
				continue
			}
			if !cited[i] {
				cited[i] = true
				return true
			}
			again = true
		}
		return again
	}
	norm := normalizeText(userText(material))
	for _, m := range sourceRE.FindAllStringSubmatch(answer, -1) {
		q := m[1]
		if !found(q, norm) || cite(q) {
			continue
		}
		// Not within one line: a quote over several lines, or one
		// shortened with "..." across them.
		nq := normalizeText(q)
		for i, l := range lines {
			if utf8.RuneCountInString(l.norm) >= 4 && strings.Contains(nq, l.norm) {
				cited[i] = true
			}
		}
		if pieces := ellipsisRE.Split(q, -1); len(pieces) > 1 {
			for _, p := range pieces {
				if utf8.RuneCountInString(normalizeText(p)) >= 4 {
					cite(p)
				}
			}
		}
	}
	var out []string
	for i, l := range lines {
		if !cited[i] {
			out = append(out, l.text)
		}
	}
	return out
}

// ownMarker: a line thane itself put into the material (see fit, readText
// and gather), not something the user wrote.
func ownMarker(l string) bool {
	l = strings.TrimSpace(l)
	return strings.HasPrefix(l, "=== file: ") && strings.HasSuffix(l, " ===") ||
		strings.HasPrefix(l, "[... ") && strings.HasSuffix(l, " bytes left out to fit the model ...]") ||
		l == "[file cut at 4 MiB]" ||
		strings.HasPrefix(l, "[output cut: ") && strings.HasSuffix(l, " more bytes]")
}

// userText is material without thane's own lines. A citation must point at
// what the user wrote: "[source: notes.txt]" says nothing about an item,
// and would otherwise be found in the "=== file: notes.txt ===" line.
func userText(material string) string {
	lines := strings.Split(material, "\n")
	keep := lines[:0]
	for _, l := range lines {
		if !ownMarker(l) {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

// leftOutSection is the part of a report that lists lines, as an indented
// block so that nothing in them is read as Markdown.
func leftOutSection(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Lines with numbers that no item cites\n\nFound by thane, not by the model. They may not matter for this job, or the model may have skipped them.\n\n")
	for i, l := range lines {
		if i == maxLeftOut {
			fmt.Fprintf(&b, "\n%d more not listed.\n", len(lines)-i)
			break
		}
		b.WriteString("    " + l + "\n")
	}
	b.WriteString("\n")
	return b.String()
}
