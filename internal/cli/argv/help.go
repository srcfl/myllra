package argv

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
)

// The help text, laid out as clap_builder's output/help_template.rs and output/usage.rs lay it
// out without the wrap_help feature: no wrapping, a terminal 100 columns wide for the choice of
// putting help on the next line, every character one column.

const (
	tab        = "  "
	nextIndent = "        "
	termWidth  = 100
	// shortSize is what "-x, " takes before a long name.
	shortSize = 4
)

// help renders c's help: the long form for --help when c has more to say, else the short one.
func (c *cmd) help(useLong bool) string {
	useLong = useLong && c.longHelpExists
	var b strings.Builder
	about := c.about
	if useLong && c.longAbout != "" {
		about = c.longAbout
	}
	if about != "" {
		b.WriteString(about + "\n")
	}
	b.WriteString("\nUsage: " + c.usage())
	if len(c.args) > 0 || len(c.subs) > 0 {
		b.WriteString("\n\n")
		c.writeAllArgs(&b, useLong)
	}
	out := b.String()
	// clap's trim_start_lines, trim_end and one closing newline.
	if i := strings.IndexByte(out, '\n'); i >= 0 && strings.TrimSpace(out[:i]) == "" {
		out = out[i+1:]
	}
	return strings.TrimRightFunc(out, unicode.IsSpace) + "\n"
}

func (c *cmd) writeAllArgs(b *strings.Builder, useLong bool) {
	var pos, opts []*arg
	var headings []string
	for _, a := range c.args {
		switch {
		case a.Heading != "":
			if !slices.Contains(headings, a.Heading) {
				headings = append(headings, a.Heading)
			}
		case a.Positional:
			pos = append(pos, a)
		default:
			opts = append(opts, a)
		}
	}
	first := true
	section := func(title string) {
		if !first {
			b.WriteString("\n\n")
		}
		first = false
		b.WriteString(title + ":\n")
	}
	if len(c.subs) > 0 {
		section("Commands")
		c.writeSubs(b)
	}
	if len(pos) > 0 {
		section("Arguments")
		writeArgs(b, pos, useLong, positionalKey)
	}
	if len(opts) > 0 {
		section("Options")
		writeArgs(b, opts, useLong, optionKey)
	}
	for _, h := range headings {
		var under []*arg
		for _, a := range c.args {
			if a.Heading == h {
				under = append(under, a)
			}
		}
		section(h)
		writeArgs(b, under, useLong, optionKey)
	}
}

type sortKey struct {
	order int
	key   string
}

func positionalKey(a *arg) sortKey { return sortKey{a.index, ""} }

// optionKey sorts by display order, then -a before -A before --long.
func optionKey(a *arg) sortKey {
	switch {
	case a.Short != 0:
		s := strings.ToLower(string(a.Short))
		if a.Short >= 'a' && a.Short <= 'z' {
			return sortKey{a.order, s + "0"}
		}
		return sortKey{a.order, s + "1"}
	case a.Long != "":
		return sortKey{a.order, a.Long}
	}
	return sortKey{a.order, "{" + a.ID}
}

func writeArgs(b *strings.Builder, args []*arg, useLong bool, key func(*arg) sortKey) {
	longest := 2
	for _, a := range args {
		w := width(a.String())
		if a.Long != "" {
			w += shortSize
		}
		longest = max(longest, w)
	}
	sorted := slices.Clone(args)
	slices.SortStableFunc(sorted, func(x, y *arg) int {
		kx, ky := key(x), key(y)
		return cmp.Or(cmp.Compare(kx.order, ky.order), cmp.Compare(kx.key, ky.key))
	})
	nextLine := slices.ContainsFunc(args, func(a *arg) bool {
		return useLong || wouldWrap(a.shortHelp(), a.specVals(useLong), longest)
	})
	for i, a := range sorted {
		if i != 0 {
			b.WriteString("\n")
			if nextLine && useLong {
				b.WriteString("\n")
			}
		}
		b.WriteString(tab)
		if a.Short != 0 {
			b.WriteString("-" + string(a.Short))
		} else if a.Long != "" {
			b.WriteString("    ")
		}
		if a.Long != "" {
			if a.Short != 0 {
				b.WriteString(", ")
			}
			b.WriteString("--" + a.Long)
		}
		b.WriteString(a.suffix())
		if !useLong && !nextLine {
			if a.Positional {
				b.WriteString(strings.Repeat(" ", longest+len(tab)-width(a.String())))
			} else if a.Long != "" {
				b.WriteString(strings.Repeat(" ", longest+len(tab)-width(a.String())-shortSize))
			} else {
				b.WriteString(strings.Repeat(" ", longest+len(tab)+4-width(a.String())-shortSize))
			}
		}
		about := a.shortHelp()
		if useLong && a.LongHelp != "" {
			about = a.LongHelp
		}
		writeHelp(b, about, a.specVals(useLong), nextLine, longest, useLong)
	}
}

// suffix is what follows the flag's names: " <N>" for an option, the name of a positional.
func (a *arg) suffix() string {
	switch {
	case a.Positional:
		return a.renderValue(a.Required)
	case a.takesValue():
		return " " + a.renderValue(a.Required)
	}
	return ""
}

func (a *arg) shortHelp() string {
	if a.Help != "" {
		return a.Help
	}
	return a.LongHelp
}

// specVals is the [default: …] and [possible values: …] after the help.
func (a *arg) specVals(useLong bool) string {
	var vals []string
	if a.takesValue() && a.Default != nil {
		vals = append(vals, "[default: "+quote(*a.Default)+"]")
	}
	if len(a.Values) > 0 {
		var quoted []string
		for _, v := range a.Values {
			quoted = append(quoted, quote(v))
		}
		vals = append(vals, "[possible values: "+strings.Join(quoted, ", ")+"]")
	}
	if useLong {
		return strings.Join(vals, "\n")
	}
	return strings.Join(vals, " ")
}

// writeHelp is HelpTemplate::help: the text after an argument or a subcommand. specsBelow puts
// the [default: …] values in a paragraph of their own, as the long help of an argument does.
func writeHelp(b *strings.Builder, about, specVals string, nextLine bool, longest int, specsBelow bool) {
	spaces := longest + 2*len(tab)
	if nextLine {
		b.WriteString("\n" + tab + nextIndent)
		spaces = len(tab) + len(nextIndent)
	}
	indent := "\n" + strings.Repeat(" ", spaces)
	help := about
	if specVals != "" && !specsBelow {
		if help != "" {
			help += " "
		}
		help += specVals
	}
	b.WriteString(strings.ReplaceAll(help, "\n", indent))
	if specVals != "" && specsBelow {
		below := specVals
		if about != "" {
			below = "\n\n" + below
		}
		b.WriteString(strings.ReplaceAll(below, "\n", indent))
	}
}

// wouldWrap is clap's choice to put the help on the line below the name because it is too long
// for the column beside it.
func wouldWrap(help, specVals string, longest int) bool {
	taken := longest + 2*len(tab)
	return termWidth >= taken && float32(taken)/float32(termWidth) > 0.40 &&
		width(help)+width(specVals) > termWidth-taken
}

func (c *cmd) writeSubs(b *strings.Builder) {
	longest := 2
	for _, s := range c.subs {
		longest = max(longest, width(s.name))
	}
	nextLine := slices.ContainsFunc(c.subs, func(s *cmd) bool { return wouldWrap(s.shortAbout(), "", longest) })
	for i, s := range c.subs {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(tab + s.name)
		if !nextLine {
			b.WriteString(strings.Repeat(" ", longest+len(tab)-width(s.name)))
		}
		writeHelp(b, s.shortAbout(), "", nextLine, longest, false)
	}
}

func (c *cmd) shortAbout() string {
	if c.about != "" {
		return c.about
	}
	return c.longAbout
}

// usage is the usage line of c's help (Usage::write_help_usage).
func (c *cmd) usage() string {
	var b strings.Builder
	b.WriteString(c.usageName + " ")
	if c.needsOptionsTag() {
		b.WriteString("[OPTIONS] ")
	}
	reqOpts, reqPos := c.required()
	for _, s := range reqOpts {
		b.WriteString(s + " ")
	}
	for _, a := range c.args {
		if !a.Positional {
			continue
		}
		if s, ok := reqPos[a.index]; ok {
			b.WriteString(s + " ")
		} else {
			b.WriteString(a.renderValue(false) + " ")
		}
	}
	if len(c.subs) > 0 {
		switch {
		case c.argsConflictWithSubs:
			out := strings.TrimRight(b.String(), " ")
			b.Reset()
			b.WriteString(out + "\n       " + c.usageName + " <COMMAND>")
		case c.subRequired:
			b.WriteString("<COMMAND>")
		default:
			b.WriteString("[COMMAND]")
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// needsOptionsTag: [OPTIONS] stands for any flag that is not -h, -V or required.
func (c *cmd) needsOptionsTag() bool {
	return slices.ContainsFunc(c.args, func(a *arg) bool {
		return !a.Positional && a.Long != "help" && a.Long != "version" &&
			a.action != actHelp && a.action != actVersion && !a.Required
	})
}

// required lists the required arguments as the usage line names them: the options in order,
// and the positionals by their index.
func (c *cmd) required() (opts []string, pos map[int]string) {
	pos = map[int]string{}
	var ids []string
	for _, a := range c.args {
		if a.Required {
			ids = append(ids, c.unrollRequires(a.ID)...)
			ids = append(ids, a.ID)
		}
	}
	for _, id := range ids {
		a := c.find(id)
		if a == nil {
			continue
		}
		if a.Positional {
			pos[a.index] = a.styled(true)
		} else if s := a.styled(true); !slices.Contains(opts, s) {
			opts = append(opts, s)
		}
	}
	return opts, pos
}

// requiredUsage is what a subcommand's usage name carries of its parent (get_required_usage_from).
func (c *cmd) requiredUsage() []string {
	opts, pos := c.required()
	indexes := make([]int, 0, len(pos))
	for i := range pos {
		indexes = append(indexes, i)
	}
	slices.Sort(indexes)
	for _, i := range indexes {
		opts = append(opts, pos[i])
	}
	return opts
}

// width is clap's display_width without the unicode feature: one column a character, and an
// escape sequence from a control character up to an 'm' takes none.
func width(s string) int {
	n := 0
	control := false
	for _, r := range s {
		if r < 0x80 && (r < 0x20 || r == 0x7f) {
			control = true
		} else if control && r == 'm' {
			control = false
			continue
		}
		if !control {
			n++
		}
	}
	return n
}

// quote is clap's Escape: a value that is empty or holds white space is shown as Rust's Debug
// shows a string.
func quote(s string) string {
	if s != "" && !strings.ContainsFunc(s, isRustWhitespace) {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isRustWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}
