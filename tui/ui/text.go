package ui

import (
	"regexp"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/internal/render"
)

// clean is a message's text made safe to draw: no escape sequences or control characters
// (render.CleanText), tabs as spaces, and no characters that show nothing but may carry hidden text.
// The zero-width joiner stays, since emoji are built with it.
func clean(s string) string {
	s = strings.ReplaceAll(render.CleanText(s), "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != 0x200d && unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// cleanLine is clean on one line.
func cleanLine(s string) string { return strings.ReplaceAll(clean(s), "\n", " ") }

// fit makes s exactly width cells wide: cut, with … as its last cell, or padded.
func fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	w := ansi.StringWidth(s)
	if w > width {
		s = ansi.Truncate(s, width, "…")
		w = ansi.StringWidth(s)
	}
	return s + strings.Repeat(" ", width-w)
}

// spread is left and right at the two ends of width cells; left is cut when both do not fit, and
// right goes when there would be nothing left of left.
func spread(left, right string, width int) string {
	room := width - ansi.StringWidth(right) - 1
	if room < 12 {
		return fit(left, width)
	}
	return fit(left, room) + " " + right
}

// wrap breaks s into lines of at most width cells, at spaces where it can. Spaces at the start of a
// line stay: they carry meaning in code and lists.
func wrap(s string, width int) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		indent := l[:len(l)-len(strings.TrimLeft(l, " "))]
		if len(indent) >= width/2 {
			indent = ""
		}
		for _, part := range strings.Split(ansi.Wrap(strings.TrimPrefix(l, indent), max(width-len(indent), 1), " "), "\n") {
			out = append(out, strings.TrimRight(indent+part, " "))
		}
	}
	return out
}

// marks finds what stands out in a line of text: `code`, an address, **strong** and @names.
var marks = regexp.MustCompile("`[^`]+`" + `|https?://[^\s<>"]+|\*\*[^*]+\*\*|(?:^|[\s([{"',;:])(@[A-Za-z0-9-]+)`)

// rich is a line of text with what stands out in it styled. me tells the names that mean the person.
func (th *theme) rich(line string, me func(name string) bool) string {
	var b strings.Builder
	at := 0
	plain := func(to int) {
		b.WriteString(line[at:to])
		at = to
	}
	for _, m := range marks.FindAllStringSubmatchIndex(line, -1) {
		from, to := m[0], m[1]
		var st lipgloss.Style
		switch {
		case m[2] >= 0:
			from = m[2]
			st = th.mention
			if me(strings.ToLower(line[from+1 : to])) {
				st = th.mentionMe
			}
		case line[from] == '`':
			st = th.code
		case line[from] == '*':
			st = th.strong
		default:
			st = th.link
		}
		plain(from)
		b.WriteString(st.Render(line[from:to]))
		at = to
	}
	plain(len(line))
	return b.String()
}
