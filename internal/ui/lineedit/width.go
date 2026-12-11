package lineedit

import (
	"sort"
	"unicode"
)

// tabWidth is how many columns a tab character is drawn as.
const tabWidth = 4

// runeWidth returns how many terminal columns a printable rune occupies:
// 0 for combining marks (Thai vowel and tone marks, accents) and invisible
// format characters, 2 for East Asian wide and fullwidth characters and
// common emoji, 1 otherwise.
func runeWidth(r rune) int {
	switch {
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case r >= 0x1160 && r <= 0x11ff: // Hangul vowels and finals join the syllable before them
		return 0
	case isWide(r):
		return 2
	}
	return 1
}

// cellWidth is how many columns the editor uses to draw r, including the
// characters it draws specially: a tab as spaces, a control character in
// caret notation (^[), a C1 control as "?".
func cellWidth(r rune) int {
	switch {
	case r == '\t':
		return tabWidth
	case r < 0x20 || r == 0x7f:
		return 2
	case r >= 0x80 && r < 0xa0:
		return 1
	}
	return runeWidth(r)
}

// attaches reports whether r is drawn on top of the character before it (a
// combining mark or an invisible format character). The cursor never stops
// in front of such a rune.
func attaches(r rune) bool {
	return r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0) && runeWidth(r) == 0
}

// wideRanges are the East Asian Wide (W) and Fullwidth (F) characters of
// Unicode's EastAsianWidth.txt for the scripts and emoji in common use,
// sorted by start. It is not the complete table: rare symbols are drawn
// one column wide, which at worst misplaces the cursor on that line.
var wideRanges = [][2]rune{
	{0x1100, 0x115f}, // Hangul Jamo initial consonants
	{0x231a, 0x231b}, // watch, hourglass
	{0x2329, 0x232a}, // angle brackets
	{0x23e9, 0x23ec},
	{0x23f0, 0x23f0},
	{0x23f3, 0x23f3},
	{0x25fd, 0x25fe},
	{0x2614, 0x2615},
	{0x2648, 0x2653}, // zodiac
	{0x267f, 0x267f},
	{0x2693, 0x2693},
	{0x26a1, 0x26a1}, // high voltage
	{0x26aa, 0x26ab},
	{0x26bd, 0x26be},
	{0x26c4, 0x26c5},
	{0x26ce, 0x26ce},
	{0x26d4, 0x26d4},
	{0x26ea, 0x26ea},
	{0x26f2, 0x26f3},
	{0x26f5, 0x26f5},
	{0x26fa, 0x26fa},
	{0x26fd, 0x26fd},
	{0x2705, 0x2705}, // check mark button
	{0x270a, 0x270b},
	{0x2728, 0x2728},
	{0x274c, 0x274c}, // cross mark
	{0x274e, 0x274e},
	{0x2753, 0x2755},
	{0x2757, 0x2757},
	{0x2795, 0x2797},
	{0x27b0, 0x27b0},
	{0x27bf, 0x27bf},
	{0x2b1b, 0x2b1c},
	{0x2b50, 0x2b50}, // star
	{0x2b55, 0x2b55},
	{0x2e80, 0x303e},   // CJK radicals, Kangxi radicals, CJK symbols and punctuation
	{0x3041, 0x33ff},   // Hiragana, Katakana, Bopomofo, Hangul compatibility Jamo, enclosed CJK
	{0x3400, 0x4dbf},   // CJK Unified Ideographs Extension A
	{0x4e00, 0x9fff},   // CJK Unified Ideographs
	{0xa000, 0xa4cf},   // Yi
	{0xa960, 0xa97f},   // Hangul Jamo Extended-A
	{0xac00, 0xd7a3},   // Hangul syllables
	{0xf900, 0xfaff},   // CJK compatibility ideographs
	{0xfe10, 0xfe19},   // vertical forms
	{0xfe30, 0xfe6f},   // CJK compatibility forms, small form variants
	{0xff00, 0xff60},   // fullwidth ASCII variants
	{0xffe0, 0xffe6},   // fullwidth signs
	{0x1b000, 0x1b2ff}, // Kana supplement and extensions
	{0x1f004, 0x1f004},
	{0x1f0cf, 0x1f0cf},
	{0x1f18e, 0x1f18e},
	{0x1f191, 0x1f19a},
	{0x1f200, 0x1f202},
	{0x1f210, 0x1f23b},
	{0x1f240, 0x1f248},
	{0x1f250, 0x1f251},
	{0x1f260, 0x1f265},
	{0x1f300, 0x1f64f}, // pictographs, emoticons
	{0x1f680, 0x1f6ff}, // transport and map symbols
	{0x1f7e0, 0x1f7eb},
	{0x1f900, 0x1faff}, // supplemental symbols and pictographs
	{0x20000, 0x2fffd}, // CJK Extensions B to F
	{0x30000, 0x3fffd}, // CJK Extension G and later
}

func isWide(r rune) bool {
	if r < wideRanges[0][0] {
		return false
	}
	i := sort.Search(len(wideRanges), func(i int) bool { return wideRanges[i][1] >= r })
	return i < len(wideRanges) && wideRanges[i][0] <= r
}
