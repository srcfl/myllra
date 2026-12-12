package mentions

import (
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/srcfl/myllra/internal/testkit/golden"
)

func p(text string) []string { return Parse(text) }

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// mentions.rs tests::at_the_start_of_the_text
func TestAtTheStartOfTheText(t *testing.T) {
	eq(t, p("@fredrik look"), []string{"fredrik"})
}

func TestAfterWhitespace(t *testing.T) {
	eq(t, p("hi @tobias and\n@anna\t@bo"), []string{"tobias", "anna", "bo"})
}

func TestAfterEachPunctuationMark(t *testing.T) {
	eq(t, p(`(@a [@b {@c "@d '@e ,@f ;@g :@h`), []string{"a", "b", "c", "d", "e", "f", "g", "h"})
}

func TestNotAfterOtherCharacters(t *testing.T) {
	for _, text := range []string{"x@fredrik", ".@fredrik", "-@fredrik"} {
		eq(t, p(text), []string{})
	}
}

func TestEmailAddressesNameNoOne(t *testing.T) {
	eq(t, p("write to fredrik@sourceful.energy today"), []string{})
	eq(t, p("a.b@c.de"), []string{})
	eq(t, p("mail fredrik@x.se or ask @fredrik"), []string{"fredrik"})
}

func TestCaseDoesNotMatter(t *testing.T) {
	eq(t, p("@Fredrik and @FREDRIK and @fredrik"), []string{"fredrik"})
	eq(t, p("@Fredrik-Claude"), []string{"fredrik-claude"})
}

func TestTrailingHyphensAreDropped(t *testing.T) {
	eq(t, p("@fredrik- said"), []string{"fredrik"})
	eq(t, p("@fredrik--"), []string{"fredrik"})
	eq(t, p("@fredrik-claude-"), []string{"fredrik-claude"})
}

func TestMustStartWithALetterOrDigit(t *testing.T) {
	eq(t, p("@-fredrik"), []string{})
	eq(t, p("@ fredrik"), []string{})
	eq(t, p("@"), []string{})
	eq(t, p("@1password"), []string{"1password"})
}

func TestPunctuationAfterTheHandleEndsIt(t *testing.T) {
	eq(t, p("@fredrik, @tobias."), []string{"fredrik", "tobias"})
	eq(t, p("@fredrik's agent"), []string{"fredrik"})
	eq(t, p("(@fredrik)"), []string{"fredrik"})
}

func TestARunIntoAnotherWordIsNoMention(t *testing.T) {
	eq(t, p("@frédéric"), []string{})
	eq(t, p("@fredrik_x"), []string{})
	eq(t, p("@fredrik@host"), []string{})
}

func TestTooLongIsNoMention(t *testing.T) {
	ok, long := strings.Repeat("a", 32), strings.Repeat("a", 33)
	eq(t, p("@"+ok), []string{ok})
	eq(t, p("@"+long), []string{})
	// Trailing hyphens do not count toward the length.
	eq(t, p("@"+strings.Repeat("b", 32)+"--"), []string{strings.Repeat("b", 32)})
}

func TestDuplicatesComeOnceInFirstOrder(t *testing.T) {
	eq(t, p("@b @a @b @A @c"), []string{"b", "a", "c"})
}

func TestUnknownHandlesAreSplitOutInOrder(t *testing.T) {
	handles := p("@zed @fredrik @nobody @tobias")
	known, unknown := SplitKnown(handles, func(h string) bool { return h == "fredrik" || h == "tobias" })
	eq(t, known, []string{"fredrik", "tobias"})
	eq(t, unknown, []string{"zed", "nobody"})
}

func TestTextOrderKeepsOnlyNamedHandles(t *testing.T) {
	stored := []string{"tobias", "fredrik"}
	eq(t, InTextOrder("@fredrik then @tobias", stored), []string{"fredrik", "tobias"})
	eq(t, InTextOrder("", stored), []string{})
}

func TestHandleShape(t *testing.T) {
	for _, s := range []string{"fredrik", "fredrik-claude", "1x", strings.Repeat("a", 32)} {
		if !IsHandle(s) {
			t.Errorf("%q is a handle", s)
		}
	}
	for _, s := range []string{strings.Repeat("a", 33), "", "-a", "Fredrik", "a_b"} {
		if IsHandle(s) {
			t.Errorf("%q is no handle", s)
		}
	}
}

// Lists that may reach the wire are never nil, so they write as [] and never as null.
func TestNoMentionsIsAnEmptyList(t *testing.T) {
	known, unknown := SplitKnown(nil, func(string) bool { return true })
	for _, got := range [][]string{Parse(""), InTextOrder("", nil), known, unknown} {
		if got == nil {
			t.Fatal("nil list")
		}
	}
}

func TestHandleShapedTakesItsOwnBound(t *testing.T) {
	forty := strings.Repeat("a", 40)
	if !HandleShaped(forty, 40) || HandleShaped(forty+"a", 40) || HandleShaped(forty, 32) {
		t.Fatal("the bound is the caller's")
	}
}

// The char classes the parser leans on must be Rust's, over every char. Rust 1.95 knows a newer
// Unicode than Go 1.26, so is_alphanumeric comes from a table made from Rust's own; whitespace
// and control are the same in both, which is why rules and secrets use unicode.IsSpace and
// unicode.IsControl. The runs below are the oracle's "chars" answer for those two.
func TestCharClassesAreRusts(t *testing.T) {
	rustWhitespace := [][2]rune{{0x9, 0xD}, {0x20, 0x20}, {0x85, 0x85}, {0xA0, 0xA0}, {0x1680, 0x1680},
		{0x2000, 0x200A}, {0x2028, 0x2029}, {0x202F, 0x202F}, {0x205F, 0x205F}, {0x3000, 0x3000}}
	rustControl := [][2]rune{{0x0, 0x1F}, {0x7F, 0x9F}}
	in := func(runs [][2]rune, c rune) bool {
		for _, run := range runs {
			if run[0] <= c && c <= run[1] {
				return true
			}
		}
		return false
	}
	for c := rune(0); c <= unicode.MaxRune; c++ {
		if unicode.IsSpace(c) != in(rustWhitespace, c) {
			t.Fatalf("unicode.IsSpace(%U) is not Rust's char::is_whitespace", c)
		}
		if unicode.IsControl(c) != in(rustControl, c) {
			t.Fatalf("unicode.IsControl(%U) is not Rust's char::is_control", c)
		}
		if goAlnum := unicode.IsLetter(c) || unicode.IsNumber(c) || unicode.Is(unicode.Other_Alphabetic, c); goAlnum && !isAlphanumeric(c) {
			t.Fatalf("%U is alphanumeric to Go but not in the Rust table", c)
		}
		if c < 0x80 && isAlphanumeric(c) != isASCIIAlphanumeric(c) {
			t.Fatalf("%U", c)
		}
	}
	// Letters and digits Unicode added after 15.0, which Go 1.26 does not know: Rust counts them.
	for _, c := range []rune{0x0363, 0x1C89, 0x105C0, 0x11380, 0x1E5D0, 0x323B0} {
		if !isAlphanumeric(c) {
			t.Errorf("%U is alphanumeric in Rust 1.95", c)
		}
	}
	for _, c := range []rune{'_', '@', '-', 0x00B7, 0x0300, 0x200D, 0x1F600, 0xD800 - 1} {
		if isAlphanumeric(c) {
			t.Errorf("%U is not alphanumeric", c)
		}
	}
}

// Every answer the Rust build gave for the oracle's cases (testdata/rust_golden.jsonl, written by
// the leaves oracle; see internal/testkit/golden) is the Go build's answer too.
func TestRustGolden(t *testing.T) {
	for _, c := range golden.Read(t) {
		switch c.Fn {
		case "mentions.parse":
			c.Same(Parse(c.Str(0)))
		case "mentions.is_handle":
			c.Same(IsHandle(c.Str(0)))
		default:
			t.Fatalf("no case %s", c.Fn)
		}
	}
}

func BenchmarkParse(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"Short", "ready"},
		{"Plain", strings.Repeat("data", 4096)},
		{"Mention", strings.Repeat("data", 4090) + " @alice @Bob"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				Parse(tc.text)
			}
		})
	}
}

func TestMentionBoundariesInUTF8Text(t *testing.T) {
	eq(t, Parse("å@one\u2003@Two… @three界 (@four) @five\u0363"), []string{"two", "four"})
	eq(t, Parse("@@one @two@three @ @four @-five @six--"), []string{"four", "six"})
}
