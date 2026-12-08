// Package rustcompat holds the small behaviours of Rust's standard library and of the url crate
// that reach a user as text: how {:?} quotes a string, how from_utf8_lossy mends bytes, how an
// io::Error reads, how a PathBuf joins, and what url::Url::parse accepts. The Rust build printed
// them in messages that are now part of the contract, so the Go build keeps them byte for byte.
//
// It imports nothing from this module, so every package may use it.
package rustcompat

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Debug is Rust's {:?} of a string: in double quotes, with \" \\ \n \r \t \0 escaped, and any
// character that does not print, or that combines with the one before it, as \u{hex}. Which
// characters those are comes from Rust 1.95's own tables (escapes.go): Go's Unicode tables are
// older, and would print some characters that Rust escaped.
func Debug(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case 0:
			b.WriteString(`\0`)
		default:
			if escapes(r) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// escapes reports whether Rust's Debug writes r as \u{…}: a character Rust 1.95's tables call
// not printable (a control or format character, a separator other than the space, a private or
// unassigned one) or grapheme extending (a combining mark and the like).
func escapes(r rune) bool {
	if r >= 0x20 && r < 0x7f {
		return false
	}
	i, _ := slices.BinarySearchFunc(rustEscapedRanges[:], r, func(span [2]rune, r rune) int {
		return cmp.Compare(span[1], r)
	})
	return i < len(rustEscapedRanges) && rustEscapedRanges[i][0] <= r
}

// Lossy is String::from_utf8_lossy: each maximal ill-formed part becomes one U+FFFD. Go's own
// conversions write one U+FFFD per bad byte, which reads differently for a cut-off sequence.
func Lossy(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b) + 8)
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r != utf8.RuneError || n > 1 {
			out.Write(b[:n])
			b = b[n:]
			continue
		}
		out.WriteRune(utf8.RuneError)
		b = b[maximalSubpart(b):]
	}
	return out.String()
}

// LossyString is Lossy for text that came in as a Go string, which may hold any bytes: an
// argument or a header as it arrived.
func LossyString(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return Lossy([]byte(s))
}

// maximalSubpart is how many bytes at the start of b begin a well-formed sequence that breaks
// off (Unicode, table 3-7), at least 1.
func maximalSubpart(b []byte) int {
	lo, hi, need := byte(0x80), byte(0xBF), 0
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		lo, need = 0xA0, 2
	case c == 0xED:
		hi, need = 0x9F, 2
	case c >= 0xE1 && c <= 0xEF:
		need = 2
	case c == 0xF0:
		lo, need = 0x90, 3
	case c == 0xF4:
		hi, need = 0x8F, 3
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) {
		if c := b[n]; c < lo || c > hi {
			break
		}
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}
