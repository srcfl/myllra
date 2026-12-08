package core

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// The router reads text the way the Rust build did: character by character, with Rust's char
// classes and str::to_lowercase. Three things set those apart from Go's unicode package, and each
// one changes which words a route matches:
//
//   - char::is_alphabetic is the derived property Alphabetic, which takes in letter numbers (Nl)
//     and Other_Alphabetic marks, such as Devanagari vowel signs, that unicode.IsLetter leaves
//     out. char::is_numeric is Nd, Nl and No, as unicode.IsNumber is.
//   - str::to_lowercase uses the full mapping: İ becomes i with a combining dot above, and Σ
//     becomes ς at the end of a word. unicode.ToLower maps one rune to one rune.
//   - Rust 1.95, which built the Rust release, has the tables of Unicode 17.0; Go 1.26 has those of
//     Unicode 15.0. The *Since15 tables below hold what Unicode 15.1 to 17.0 added or changed, so
//     that letters and digits of the newer scripts are read as the Rust build read them. Once Go's
//     unicode.Version reaches 17.0.0 they are redundant, and harmless.
//
// TestCharClassesAreRusts checks every code point against what Rust 1.95 answered.

// rustIsAlphanumeric is char::is_alphanumeric.
func rustIsAlphanumeric(r rune) bool { return rustIsAlphabetic(r) || rustIsNumeric(r) }

// rustIsAlphabetic is char::is_alphabetic: the derived property Alphabetic.
func rustIsAlphabetic(r rune) bool {
	return unicode.IsLetter(r) || unicode.In(r, unicode.Nl, unicode.Other_Alphabetic, alphabeticSince15)
}

// rustIsNumeric is char::is_numeric: general category Nd, Nl or No.
func rustIsNumeric(r rune) bool { return unicode.IsNumber(r) || unicode.Is(numericSince15, r) }

// rustLowercase is str::to_lowercase: each character's full lowercase mapping, and Σ as ς where
// it ends a word (Final_Sigma, the one contextual mapping Rust applies).
func rustLowercase(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range s {
		switch r {
		case 'İ':
			b.WriteString("i̇")
		case 'Σ':
			if finalSigma(s, i) {
				b.WriteRune('ς')
			} else {
				b.WriteRune('σ')
			}
		default:
			b.WriteRune(rustLowerSince15.ToLower(r))
		}
	}
	return b.String()
}

// finalSigma reports whether the Σ at byte i of s ends a word: a cased character comes before it
// and none after it, case-ignorable characters such as apostrophes and accents skipped.
func finalSigma(s string, i int) bool {
	casedBefore := false
	for before := s[:i]; before != ""; {
		r, size := utf8.DecodeLastRuneInString(before)
		before = before[:len(before)-size]
		if !caseIgnorable(r) {
			casedBefore = isCased(r)
			break
		}
	}
	if !casedBefore {
		return false
	}
	for _, r := range s[i+len("Σ"):] {
		if !caseIgnorable(r) {
			return !isCased(r)
		}
	}
	return true
}

// caseIgnorable is the derived property Case_Ignorable: Mn, Me, Cf, Lm, Sk and the word-break
// classes MidLetter, MidNumLet and Single_Quote.
func caseIgnorable(r rune) bool {
	if r == 0x1171E { // Ahom: Mn until Unicode 16, Mc since.
		return false
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk, wordBreakMid, caseIgnorableSince15)
}

// isCased is the derived property Cased: Lu, Ll, Lt, Other_Lowercase and Other_Uppercase.
func isCased(r rune) bool {
	if r == 0x0295 { // ʕ: Ll until Unicode 16, Lo since.
		return false
	}
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase, casedSince15)
}

// wordBreakMid is Word_Break=MidLetter, MidNumLet and Single_Quote.
var wordBreakMid = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x0027, Hi: 0x0027, Stride: 1},
		{Lo: 0x002e, Hi: 0x002e, Stride: 1},
		{Lo: 0x003a, Hi: 0x003a, Stride: 1},
		{Lo: 0x00b7, Hi: 0x00b7, Stride: 1},
		{Lo: 0x0387, Hi: 0x0387, Stride: 1},
		{Lo: 0x055f, Hi: 0x055f, Stride: 1},
		{Lo: 0x05f4, Hi: 0x05f4, Stride: 1},
		{Lo: 0x2018, Hi: 0x2019, Stride: 1},
		{Lo: 0x2024, Hi: 0x2024, Stride: 1},
		{Lo: 0x2027, Hi: 0x2027, Stride: 1},
		{Lo: 0xfe13, Hi: 0xfe13, Stride: 1},
		{Lo: 0xfe52, Hi: 0xfe52, Stride: 1},
		{Lo: 0xfe55, Hi: 0xfe55, Stride: 1},
		{Lo: 0xff07, Hi: 0xff07, Stride: 1},
		{Lo: 0xff0e, Hi: 0xff0e, Stride: 1},
		{Lo: 0xff1a, Hi: 0xff1a, Stride: 1},
	},
	LatinOffset: 4,
}

// alphabeticSince15 is what Unicode 15.1 to 17.0 made Alphabetic.
var alphabeticSince15 = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x0363, Hi: 0x036f, Stride: 1},
		{Lo: 0x088f, Hi: 0x088f, Stride: 1},
		{Lo: 0x0897, Hi: 0x0897, Stride: 1},
		{Lo: 0x0c5c, Hi: 0x0c5c, Stride: 1},
		{Lo: 0x0cdc, Hi: 0x0cdc, Stride: 1},
		{Lo: 0x1c89, Hi: 0x1c8a, Stride: 1},
		{Lo: 0x1dd3, Hi: 0x1de6, Stride: 1},
		{Lo: 0xa7cb, Hi: 0xa7cf, Stride: 1},
		{Lo: 0xa7d2, Hi: 0xa7d2, Stride: 1},
		{Lo: 0xa7d4, Hi: 0xa7d4, Stride: 1},
		{Lo: 0xa7da, Hi: 0xa7dc, Stride: 1},
		{Lo: 0xa7f1, Hi: 0xa7f1, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x105c0, Hi: 0x105f3, Stride: 1},
		{Lo: 0x10940, Hi: 0x10959, Stride: 1},
		{Lo: 0x10d4a, Hi: 0x10d65, Stride: 1},
		{Lo: 0x10d69, Hi: 0x10d69, Stride: 1},
		{Lo: 0x10d6f, Hi: 0x10d85, Stride: 1},
		{Lo: 0x10ec2, Hi: 0x10ec7, Stride: 1},
		{Lo: 0x10efa, Hi: 0x10efc, Stride: 1},
		{Lo: 0x11380, Hi: 0x11389, Stride: 1},
		{Lo: 0x1138b, Hi: 0x1138b, Stride: 1},
		{Lo: 0x1138e, Hi: 0x1138e, Stride: 1},
		{Lo: 0x11390, Hi: 0x113b5, Stride: 1},
		{Lo: 0x113b7, Hi: 0x113c0, Stride: 1},
		{Lo: 0x113c2, Hi: 0x113c2, Stride: 1},
		{Lo: 0x113c5, Hi: 0x113c5, Stride: 1},
		{Lo: 0x113c7, Hi: 0x113ca, Stride: 1},
		{Lo: 0x113cc, Hi: 0x113cd, Stride: 1},
		{Lo: 0x113d1, Hi: 0x113d1, Stride: 1},
		{Lo: 0x113d3, Hi: 0x113d3, Stride: 1},
		{Lo: 0x11b60, Hi: 0x11b67, Stride: 1},
		{Lo: 0x11bc0, Hi: 0x11be0, Stride: 1},
		{Lo: 0x11db0, Hi: 0x11ddb, Stride: 1},
		{Lo: 0x13460, Hi: 0x143fa, Stride: 1},
		{Lo: 0x16100, Hi: 0x1612e, Stride: 1},
		{Lo: 0x16d40, Hi: 0x16d6c, Stride: 1},
		{Lo: 0x16ea0, Hi: 0x16eb8, Stride: 1},
		{Lo: 0x16ebb, Hi: 0x16ed3, Stride: 1},
		{Lo: 0x16ff2, Hi: 0x16ff6, Stride: 1},
		{Lo: 0x187f8, Hi: 0x187ff, Stride: 1},
		{Lo: 0x18cff, Hi: 0x18cff, Stride: 1},
		{Lo: 0x18d09, Hi: 0x18d1e, Stride: 1},
		{Lo: 0x18d80, Hi: 0x18df2, Stride: 1},
		{Lo: 0x1e5d0, Hi: 0x1e5ed, Stride: 1},
		{Lo: 0x1e5f0, Hi: 0x1e5f0, Stride: 1},
		{Lo: 0x1e6c0, Hi: 0x1e6de, Stride: 1},
		{Lo: 0x1e6e0, Hi: 0x1e6f5, Stride: 1},
		{Lo: 0x1e6fe, Hi: 0x1e6ff, Stride: 1},
		{Lo: 0x2b73a, Hi: 0x2b73f, Stride: 1},
		{Lo: 0x2cea2, Hi: 0x2cead, Stride: 1},
		{Lo: 0x2ebf0, Hi: 0x2ee5d, Stride: 1},
		{Lo: 0x323b0, Hi: 0x33479, Stride: 1},
	},
}

// numericSince15 is the digits and numbers Unicode 16.0 and 17.0 added.
var numericSince15 = &unicode.RangeTable{
	R32: []unicode.Range32{
		{Lo: 0x10d40, Hi: 0x10d49, Stride: 1},
		{Lo: 0x116d0, Hi: 0x116e3, Stride: 1},
		{Lo: 0x11bf0, Hi: 0x11bf9, Stride: 1},
		{Lo: 0x11de0, Hi: 0x11de9, Stride: 1},
		{Lo: 0x16130, Hi: 0x16139, Stride: 1},
		{Lo: 0x16d70, Hi: 0x16d79, Stride: 1},
		{Lo: 0x16ff4, Hi: 0x16ff6, Stride: 1},
		{Lo: 0x1ccf0, Hi: 0x1ccf9, Stride: 1},
		{Lo: 0x1e5f1, Hi: 0x1e5fa, Stride: 1},
	},
}

// caseIgnorableSince15 is what Unicode 16.0 and 17.0 made Case_Ignorable.
var caseIgnorableSince15 = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x0897, Hi: 0x0897, Stride: 1},
		{Lo: 0x1acf, Hi: 0x1add, Stride: 1},
		{Lo: 0x1ae0, Hi: 0x1aeb, Stride: 1},
		{Lo: 0xa7f1, Hi: 0xa7f1, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x10d4e, Hi: 0x10d4e, Stride: 1},
		{Lo: 0x10d69, Hi: 0x10d6d, Stride: 1},
		{Lo: 0x10d6f, Hi: 0x10d6f, Stride: 1},
		{Lo: 0x10ec5, Hi: 0x10ec5, Stride: 1},
		{Lo: 0x10efa, Hi: 0x10efc, Stride: 1},
		{Lo: 0x113bb, Hi: 0x113c0, Stride: 1},
		{Lo: 0x113ce, Hi: 0x113ce, Stride: 1},
		{Lo: 0x113d0, Hi: 0x113d0, Stride: 1},
		{Lo: 0x113d2, Hi: 0x113d2, Stride: 1},
		{Lo: 0x113e1, Hi: 0x113e2, Stride: 1},
		{Lo: 0x11b60, Hi: 0x11b60, Stride: 1},
		{Lo: 0x11b62, Hi: 0x11b64, Stride: 1},
		{Lo: 0x11b66, Hi: 0x11b66, Stride: 1},
		{Lo: 0x11dd9, Hi: 0x11dd9, Stride: 1},
		{Lo: 0x11f5a, Hi: 0x11f5a, Stride: 1},
		{Lo: 0x1611e, Hi: 0x16129, Stride: 1},
		{Lo: 0x1612d, Hi: 0x1612f, Stride: 1},
		{Lo: 0x16d40, Hi: 0x16d42, Stride: 1},
		{Lo: 0x16d6b, Hi: 0x16d6c, Stride: 1},
		{Lo: 0x16ff2, Hi: 0x16ff3, Stride: 1},
		{Lo: 0x1e5ee, Hi: 0x1e5ef, Stride: 1},
		{Lo: 0x1e6e3, Hi: 0x1e6e3, Stride: 1},
		{Lo: 0x1e6e6, Hi: 0x1e6e6, Stride: 1},
		{Lo: 0x1e6ee, Hi: 0x1e6ef, Stride: 1},
		{Lo: 0x1e6f5, Hi: 0x1e6f5, Stride: 1},
		{Lo: 0x1e6ff, Hi: 0x1e6ff, Stride: 1},
	},
}

// casedSince15 is the cased letters Unicode 16.0 and 17.0 added.
var casedSince15 = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x1c89, Hi: 0x1c8a, Stride: 1},
		{Lo: 0xa7cb, Hi: 0xa7cf, Stride: 1},
		{Lo: 0xa7d2, Hi: 0xa7d2, Stride: 1},
		{Lo: 0xa7d4, Hi: 0xa7d4, Stride: 1},
		{Lo: 0xa7da, Hi: 0xa7dc, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x10d50, Hi: 0x10d65, Stride: 1},
		{Lo: 0x10d70, Hi: 0x10d85, Stride: 1},
		{Lo: 0x16ea0, Hi: 0x16eb8, Stride: 1},
		{Lo: 0x16ebb, Hi: 0x16ed3, Stride: 1},
	},
}

// rustLowerSince15 is the lowercase mappings of the capitals Unicode 16.0 and 17.0 added.
var rustLowerSince15 = unicode.SpecialCase{
	{Lo: 0x1c89, Hi: 0x1c89, Delta: [unicode.MaxCase]rune{0, 1, 0}},
	{Lo: 0xa7cb, Hi: 0xa7cb, Delta: [unicode.MaxCase]rune{0, -42343, 0}},
	{Lo: 0xa7cc, Hi: 0xa7cc, Delta: [unicode.MaxCase]rune{0, 1, 0}},
	{Lo: 0xa7ce, Hi: 0xa7ce, Delta: [unicode.MaxCase]rune{0, 1, 0}},
	{Lo: 0xa7d2, Hi: 0xa7d2, Delta: [unicode.MaxCase]rune{0, 1, 0}},
	{Lo: 0xa7d4, Hi: 0xa7d4, Delta: [unicode.MaxCase]rune{0, 1, 0}},
	{Lo: 0xa7da, Hi: 0xa7da, Delta: [unicode.MaxCase]rune{0, 1, 0}},
	{Lo: 0xa7dc, Hi: 0xa7dc, Delta: [unicode.MaxCase]rune{0, -42561, 0}},
	{Lo: 0x10d50, Hi: 0x10d65, Delta: [unicode.MaxCase]rune{0, 32, 0}},
	{Lo: 0x16ea0, Hi: 0x16eb8, Delta: [unicode.MaxCase]rune{0, 27, 0}},
}
