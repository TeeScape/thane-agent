package jobs

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// citeRules asks for a source on every item. thane checks each one against
// the material afterwards, because small models mix up which value belongs
// to which line.
//
// It does not offer a word such as NONE for "nothing to report": told of
// one, qwen2.5:3b answered NONE to notes full of appointments. A model
// that says NONE by itself is still understood (see checkCitations).
const citeRules = `Write one item per line. End every item with where it came from, copied word for word from the material, in this form:
- <the item, in your words> [source: the exact text]
For example:
- Meeting with the bank on 3 March [source: bank meeting 3 March 14:00]
Copy a short piece (a few words up to one line) without changing it. Write numbers, dates and amounts exactly as the material writes them. Write nothing else: no introduction, no closing remarks. The source is always text from inside the material, never a file name.`

// sourceRE finds [source: ...] (or [ที่มา: ...]) citations.
var sourceRE = regexp.MustCompile(`\[(?i:source|ที่มา)\s*[:：]\s*([^\]\n]+?)\s*\]`)

// numberRE finds numbers: digits with optional thousands separators and
// decimals (8,500 / 10:00 parts / 2027 / 3.5).
var numberRE = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)

// citeResult counts what checkCitations found.
type citeResult struct {
	Checked      int // citations looked up
	NotFound     int // citation text not in the material
	BadNumbers   int // item lines with a number missing from their citation
	Uncited      int // item lines without any citation
	Bare         int // citations with no item on their line
	ItemsChecked int // item lines seen
}

func (c *citeResult) add(o citeResult) {
	c.Checked += o.Checked
	c.NotFound += o.NotFound
	c.BadNumbers += o.BadNumbers
	c.Uncited += o.Uncited
	c.Bare += o.Bare
	c.ItemsChecked += o.ItemsChecked
}

func (c citeResult) problems() int { return c.NotFound + c.BadNumbers + c.Uncited + c.Bare }

func (c citeResult) String() string {
	if c.ItemsChecked == 0 {
		return "no items: the model reported nothing (small models sometimes do this wrongly; look at the material if you expected items)"
	}
	s := fmt.Sprintf("%d item(s): %d citation(s) checked, %d not found in the material, %d with numbers not in their citation, %d without a citation",
		c.ItemsChecked, c.Checked, c.NotFound, c.BadNumbers, c.Uncited)
	if c.Bare > 0 {
		s += fmt.Sprintf(", %d citation(s) with no item", c.Bare)
	}
	return s
}

// checkCitations checks every citation in answer against material and
// marks the problems inline, so the reader sees which items not to trust.
func checkCitations(answer, material string) (string, citeResult) {
	var res citeResult
	norm := normalizeText(userText(material))
	lines := strings.Split(answer, "\n")
	inTable := false
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		isSep := tableSepRE.MatchString(trim)
		isRow := strings.HasPrefix(trim, "|")
		item := false
		switch {
		case isSep:
			inTable = true
		case isRow:
			item = inTable // a body row; the header comes before the separator
		default:
			inTable = false
			// Any line that says something counts, whatever its shape: a
			// claim must not escape the check. Only headings and the NONE
			// answer do not (the prompt asks for no lead-in text).
			item = !strings.HasPrefix(trim, "#") &&
				!strings.EqualFold(strings.Trim(trim, "*_ ."), "NONE") &&
				!controlLineRE.MatchString(trim) && !reasonsHeadRE.MatchString(trim)
		}

		cites := sourceRE.FindAllStringSubmatchIndex(line, -1)
		if len(cites) == 0 {
			if item && hasContent(trim) {
				res.ItemsChecked++
				res.Uncited++
				lines[i] = line + " _(no source: check this)_"
			}
			continue
		}
		// A line with a citation is an item whatever its shape, but it
		// must say something besides the citation.
		res.ItemsChecked++
		rest := sourceRE.ReplaceAllString(line, " ")
		bare := !hasContent(rest) || isOnlyListNumber(rest)
		// Look up each citation; mark the ones not in the material.
		var quoted []string
		var b strings.Builder
		last := 0
		for _, m := range cites {
			q := line[m[2]:m[3]]
			res.Checked++
			b.WriteString(line[last:m[1]])
			last = m[1]
			if found(q, norm) {
				quoted = append(quoted, q)
			} else {
				res.NotFound++
				b.WriteString(" _(source NOT FOUND in the material: check this)_")
			}
		}
		b.WriteString(line[last:])
		marked := b.String()
		if bare {
			res.Bare++
			lines[i] = marked + " _(source with no item: the model did not say what it found here)_"
			continue
		}

		// Numbers on the line (outside citations) must appear in a
		// citation that was found.
		if len(quoted) > 0 {
			srcNums := map[string]bool{}
			for _, q := range quoted {
				for _, n := range numberRE.FindAllString(q, -1) {
					srcNums[plainNumber(n)] = true
				}
			}
			var missing []string
			// Leave out only the list marker itself ("2. "), not the same
			// number elsewhere in the item.
			for _, n := range numberRE.FindAllString(listNumRE.ReplaceAllString(rest, ""), -1) {
				if !srcNums[plainNumber(n)] {
					missing = append(missing, n)
				}
			}
			if len(missing) > 0 {
				res.BadNumbers++
				marked += fmt.Sprintf(" _(%s not in its source: check this)_", strings.Join(missing, ", "))
			}
		}
		lines[i] = marked
	}
	return strings.Join(lines, "\n"), res
}

var (
	tableSepRE = regexp.MustCompile(`^\|?(?:\s*:?-{2,}:?\s*\|)+\s*:?-*:?\s*\|?$`)
	listNumRE  = regexp.MustCompile(`^\s*(?:[-*+•]\s+)?(\d+)[.)]\s`)
	// Triage's own control lines, which carry no claim of their own.
	controlLineRE = regexp.MustCompile(`(?i)^[*_\s]*verdict\s*[:：]\s*(?:ok|escalate)[*_.\s]*$`)
	ellipsisRE    = regexp.MustCompile(`\.\.\.+|…`)
)

// hasContent: more than markup and separators.
func hasContent(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// isOnlyListNumber: the text is just a list marker such as "- " or "2. ".
func isOnlyListNumber(s string) bool {
	return strings.Trim(listNumRE.ReplaceAllString(s+" ", ""), "-*+•|: \t") == ""
}

// found reports whether a citation occurs in the normalized material. A
// citation shortened with "..." matches when each piece occurs, in order.
func found(q, normMaterial string) bool {
	q = strings.Trim(strings.TrimSpace(q), "\"'“”‘’`«»")
	pieces := ellipsisRE.Split(q, -1)
	pos := 0
	matched := false
	for _, p := range pieces {
		p = normalizeText(p)
		if p == "" {
			continue
		}
		matched = true
		i := strings.Index(normMaterial[pos:], p)
		if i < 0 {
			return false
		}
		pos += i + len(p)
	}
	return matched
}

// normalizeText lowercases and collapses white space.
func normalizeText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// plainNumber drops thousands separators: 8,500 and 8500 are one number.
func plainNumber(n string) string {
	return strings.ReplaceAll(strings.TrimRight(n, ","), ",", "")
}
