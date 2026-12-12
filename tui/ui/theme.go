package ui

import (
	"hash/fnv"
	"image/color"

	"charm.land/lipgloss/v2"
)

// theme is every style of the screen. The terminal's own text colour and background stay, so it looks
// at home in any of them; Bubble Tea leaves the colours out where NO_COLOR says so and brings them
// down to what the terminal can show.
type theme struct {
	accent, muted, faint, good, warn, bad color.Color
	names                                 []color.Color

	brand, title, strong, dim, rule     lipgloss.Style
	link, code, mention, mentionMe      lipgloss.Style
	picked, heading, unread, pill       lipgloss.Style
	ok, waiting, trouble, selected, key lipgloss.Style
}

func newTheme(dark bool) *theme {
	pick := lipgloss.LightDark(dark)
	c := func(light, dark string) color.Color { return pick(lipgloss.Color(light), lipgloss.Color(dark)) }
	th := &theme{
		accent: c("#3451D1", "#8AA6FF"), muted: c("#656D76", "#8B949E"), faint: c("#C4CAD0", "#3D444D"),
		good: c("#1A7F4B", "#56C991"), warn: c("#9A6700", "#E9B35C"), bad: c("#CF222E", "#FF7B72"),
		names: []color.Color{
			c("#0B7285", "#63C7D6"), c("#862E9C", "#D69CEB"), c("#1864AB", "#79B8FF"), c("#A14B00", "#F0A46B"),
			c("#2B7A3E", "#8CCB85"), c("#A61E5B", "#F592B8"), c("#5F3DC4", "#B3A1FF"), c("#6B6100", "#D6C65C"),
		},
	}
	fg := func(c color.Color) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }
	row := c("#E7ECF7", "#262C38")
	th.brand, th.title, th.strong = fg(th.accent).Bold(true), lipgloss.NewStyle().Bold(true), lipgloss.NewStyle().Bold(true)
	th.dim, th.rule = fg(th.muted), fg(th.faint)
	th.link, th.code = fg(th.accent).Underline(true), fg(th.warn)
	th.mention, th.mentionMe = fg(th.accent), fg(th.accent).Bold(true).Background(row)
	th.picked, th.heading = lipgloss.NewStyle().Bold(true).Background(row), fg(th.muted).Bold(true)
	th.unread, th.pill = fg(th.accent).Bold(true), lipgloss.NewStyle().Bold(true).Reverse(true).Foreground(th.accent)
	th.ok, th.waiting, th.trouble = fg(th.good), fg(th.warn), fg(th.bad)
	th.selected, th.key = fg(th.accent).Bold(true), lipgloss.NewStyle().Bold(true)
	return th
}

// name is a style of its own for each handle, the same in every run.
func (th *theme) name(handle string) lipgloss.Style {
	h := fnv.New32a()
	_, _ = h.Write([]byte(handle))
	return lipgloss.NewStyle().Bold(true).Foreground(th.names[h.Sum32()%uint32(len(th.names))])
}
