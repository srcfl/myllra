package argv

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Command is one node of the command tree.
type Command struct {
	Name string
	// Aliases are other names the command answers to; help does not show them (clap's alias).
	Aliases []string
	// About is the first line of the help, and the line in the parent's list of commands.
	About string
	// LongHelp is the whole text that --help shows in place of About, if it says more.
	LongHelp string
	Args     []Arg
	Subs     []*Command
	// SubRequired: a command with Subs that cannot run by itself. Given no argument at all it
	// prints its help to standard error; given only flags it is a usage error.
	SubRequired bool
	// ArgsConflictWithSubs is clap's args_conflicts_with_subcommands: once a flag of this
	// command is given, the words after it are no longer taken for subcommands.
	ArgsConflictWithSubs bool
}

// Arg is one flag or positional argument.
type Arg struct {
	// ID is the name the parsed value is found under, and the name conflicts and requirements
	// refer to.
	ID    string
	Long  string
	Short rune
	// Alias is another long name the flag answers to; help does not show it.
	Alias      string
	Positional bool
	// ValueName is the placeholder in help and errors, such as N in --limit <N>. Empty means ID.
	ValueName string
	Help      string
	// LongHelp is what --help shows in place of Help, if it says more.
	LongHelp string
	// Heading puts the flag under its own heading in the help, such as "Global options".
	Heading string
	// Global flags are taken anywhere after the command that declares them too.
	Global bool
	// Flag takes no value.
	Flag bool
	// Multiple: a flag that may be given again, one value each time (clap's Append).
	Multiple bool
	Required bool
	Default  *string
	// Values are the only values the argument takes (clap's possible values).
	Values []string
	// Path takes any bytes but no empty value (clap's PathBuf parser).
	Path bool
	// Parse checks and converts a value; nil keeps it as a string. Its error text follows
	// "invalid value 'V' for 'ARG': " in the usage error.
	Parse          func(string) (any, error)
	Conflicts      []string
	Requires       []string
	RequiredUnless []string
}

// Matches is a parsed command line: the path of subcommands and the values found.
type Matches struct {
	Path []string
	// Values holds the values given for every command on Path, global flags included, and the
	// defaults of the arguments that were not given. A flag that was given holds true. Where
	// two commands on the path set the same global flag, the later one wins.
	Values map[string][]any
}

// Has reports whether id was given, or has a default.
func (m *Matches) Has(id string) bool { return len(m.Values[id]) > 0 }

// Flag reports whether the flag id was given.
func (m *Matches) Flag(id string) bool {
	v, _ := Get[bool](m, id)
	return v
}

// Get returns the first value of id, converted to T.
func Get[T any](m *Matches, id string) (T, bool) {
	var zero T
	vals := m.Values[id]
	if len(vals) == 0 {
		return zero, false
	}
	v, ok := vals[0].(T)
	return v, ok
}

// Opt returns the first value of id as a pointer, or nil when it was not given.
func Opt[T any](m *Matches, id string) *T {
	v, ok := Get[T](m, id)
	if !ok {
		return nil
	}
	return &v
}

// All returns every value of id, converted to T.
func All[T any](m *Matches, id string) []T {
	var out []T
	for _, v := range m.Values[id] {
		if t, ok := v.(T); ok {
			out = append(out, t)
		}
	}
	return out
}

// Kind tells a parse that ended without a command from one that failed.
type Kind int

const (
	// KindError is a usage error: one line, exit 1.
	KindError Kind = iota
	// KindHelp and KindVersion print to standard output, exit 0.
	KindHelp
	KindVersion
	// KindHelpOnMissing prints the help to standard error, exit 1.
	KindHelpOnMissing
)

// Error is a parse that did not give a command. For KindError, Text is the first line of the
// message clap wrote, without its "error: " prefix; otherwise it is the help or version text,
// ending in a newline.
type Error struct {
	Kind Kind
	Text string
}

func (e *Error) Error() string { return e.Text }

// usageError cuts msg to its first line the way the Rust build did (str::lines), since only that
// line is ever shown.
func usageError(msg string) *Error {
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSuffix(msg[:i], "\r")
	}
	return &Error{Kind: KindError, Text: msg}
}

// Parse parses args (without the program name) against root. version is what --version prints
// after the root's name; empty leaves the root without --version.
func Parse(root *Command, version string, args []string) (*Matches, error) {
	c := build(root, version)
	m := newMatcher()
	if err := getMatches(c, m, args, 0); err != nil {
		return nil, err
	}
	out := &Matches{Values: map[string][]any{}}
	for level := m; level != nil; level = level.sub {
		if level.subName != "" {
			out.Path = append(out.Path, level.subName)
		}
		for _, id := range level.order {
			ma := level.args[id]
			if ma.explicit || ma.arg.Default != nil {
				out.Values[id] = ma.vals
			}
		}
	}
	return out, nil
}

// ---- the built tree ----

type action int

const (
	actSet action = iota
	actAppend
	actSetTrue
	actHelp
	actVersion
)

// unbounded is a maximum number of values without a limit.
const unbounded = -1

// builtinOrder is clap's display order for what it adds itself: -h and -V, the help command.
const builtinOrder = 999

type arg struct {
	Arg
	action   action
	min, max int // values per occurrence
	order    int // display order among the flags
	index    int // place among the positionals, from 1
}

type cmd struct {
	name, about, longAbout string
	aliases                []string
	args                   []*arg
	subs                   []*cmd
	subRequired            bool
	argsConflictWithSubs   bool
	// binName is the command as typed, such as "myllra lease"; usageName is what its usage line
	// starts with, the parent's required arguments included.
	binName, usageName string
	longHelpExists     bool
	isHelpCmd          bool
	version            string
}

const helpAbout = "Print this message or the help of the given subcommand(s)"

// build turns the tree into what the parser walks: global flags copied into every command below
// the one that declares them, -h and -V added, positionals numbered and a help command added
// wherever there are subcommands, as clap's Command::_build_self does.
func build(root *Command, version string) *cmd {
	return buildCmd(root, nil, root.Name, root.Name, version)
}

func buildCmd(src *Command, inherited []*arg, binName, usageName, version string) *cmd {
	c := &cmd{
		name:                 src.Name,
		about:                src.About,
		longAbout:            src.LongHelp,
		aliases:              src.Aliases,
		subRequired:          src.SubRequired,
		argsConflictWithSubs: src.ArgsConflictWithSubs,
		binName:              binName,
		usageName:            usageName,
		version:              version,
	}
	order := 0
	for _, a := range src.Args {
		ar := &arg{Arg: a, action: actSet, min: 1, max: 1}
		switch {
		case a.Flag:
			ar.action, ar.min, ar.max = actSetTrue, 0, 0
		case a.Multiple && a.Positional:
			ar.action, ar.max = actAppend, unbounded
		case a.Multiple:
			ar.action = actAppend
		}
		if !a.Positional {
			ar.order = order
			order++
		}
		c.args = append(c.args, ar)
	}
	for _, g := range inherited {
		if c.find(g.ID) == nil {
			c.args = append(c.args, g)
		}
	}
	c.longHelpExists = c.longAbout != ""
	for _, a := range c.args {
		if a.LongHelp != "" {
			c.longHelpExists = true
		}
	}
	help := &arg{Arg: Arg{ID: "help", Long: "help", Short: 'h', Help: "Print help"},
		action: actHelp, order: builtinOrder}
	if c.longHelpExists {
		help.Help = "Print help (see more with '--help')"
		help.LongHelp = "Print help (see a summary with '-h')"
	}
	c.args = append(c.args, help)
	if version != "" {
		c.args = append(c.args, &arg{Arg: Arg{ID: "version", Long: "version", Short: 'V', Help: "Print version"},
			action: actVersion, order: builtinOrder})
	}
	index := 1
	for _, a := range c.args {
		if a.Positional {
			a.index = index
			index++
		}
	}
	if len(src.Subs) == 0 {
		return c
	}
	var globals []*arg
	for _, a := range c.args {
		if a.Global {
			globals = append(globals, a)
		}
	}
	mid := " "
	if !c.argsConflictWithSubs {
		for _, s := range c.requiredUsage() {
			mid += s + " "
		}
	}
	for _, s := range src.Subs {
		c.subs = append(c.subs, buildCmd(s, globals, binName+" "+s.Name, binName+mid+s.Name, ""))
	}
	c.subs = append(c.subs, &cmd{
		name:      "help",
		about:     helpAbout,
		binName:   binName + " help",
		usageName: binName + mid + "help",
		isHelpCmd: true,
		args: []*arg{{Arg: Arg{ID: "subcommand", Positional: true, ValueName: "COMMAND",
			Help: "Print help for the subcommand(s)", Multiple: true},
			action: actAppend, min: 0, max: unbounded, index: 1}},
	})
	return c
}

func (c *cmd) find(id string) *arg {
	for _, a := range c.args {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (c *cmd) findLong(name string) *arg {
	for _, a := range c.args {
		if a.Long != "" && (a.Long == name || a.Alias != "" && a.Alias == name) {
			return a
		}
	}
	return nil
}

func (c *cmd) findShort(r rune) *arg {
	for _, a := range c.args {
		if a.Short != 0 && a.Short == r {
			return a
		}
	}
	return nil
}

func (c *cmd) positional(index int) *arg {
	for _, a := range c.args {
		if a.Positional && a.index == index {
			return a
		}
	}
	return nil
}

func (c *cmd) hasPositionals() bool {
	return slices.ContainsFunc(c.args, func(a *arg) bool { return a.Positional })
}

func (c *cmd) findSub(name string) *cmd {
	for _, s := range c.subs {
		if s.name == name || slices.Contains(s.aliases, name) {
			return s
		}
	}
	return nil
}

func (a *arg) takesValue() bool { return a.action == actSet || a.action == actAppend }

func (a *arg) multiple() bool { return a.action == actAppend }

func (a *arg) valueName() string {
	if a.ValueName != "" {
		return a.ValueName
	}
	return a.ID
}

// String is how clap names an argument in help and errors: --limit <N>, <CHANNEL>, [TEXT].
func (a *arg) String() string { return a.styled(a.Required) }

func (a *arg) styled(required bool) string {
	var b strings.Builder
	if a.Long != "" {
		b.WriteString("--" + a.Long)
	} else if a.Short != 0 {
		b.WriteString("-" + string(a.Short))
	}
	if a.takesValue() && !a.Positional {
		b.WriteString(" ")
	}
	if a.takesValue() || a.Positional {
		b.WriteString(a.renderValue(required))
	}
	return b.String()
}

// renderValue is clap's Arg::render_arg_val for one value name.
func (a *arg) renderValue(required bool) string {
	name := a.valueName()
	pastMin := a.min <= 0
	var optional bool
	if a.Positional {
		optional = !required || pastMin
	} else {
		optional = a.min != 0 && pastMin
	}
	out := "<" + name + ">"
	if optional {
		out = "[" + name + "]"
	}
	if a.max == unbounded || 1 < a.max || (a.Positional && a.action == actAppend) {
		out += "..."
	}
	return out
}

// ---- parsing, after clap_builder's parser/parser.rs ----

type ident int

const (
	identLong ident = iota
	identShort
	identIndex
)

type matched struct {
	arg      *arg
	vals     []any
	explicit bool
}

type pendingArg struct {
	arg   *arg
	ident ident
	raw   []string
}

type matcher struct {
	order   []string
	args    map[string]*matched
	pending *pendingArg
	sub     *matcher
	subName string
}

func newMatcher() *matcher { return &matcher{args: map[string]*matched{}} }

func (m *matcher) remove(id string) bool {
	if _, ok := m.args[id]; !ok {
		return false
	}
	delete(m.args, id)
	m.order = slices.DeleteFunc(m.order, func(o string) bool { return o == id })
	return true
}

func (m *matcher) start(a *arg, explicit bool) *matched {
	ma, ok := m.args[a.ID]
	if !ok {
		ma = &matched{arg: a}
		m.args[a.ID] = ma
		m.order = append(m.order, a.ID)
	}
	ma.explicit = explicit
	return ma
}

func (m *matcher) explicit(id string) bool {
	ma, ok := m.args[id]
	return ok && ma.explicit
}

func (m *matcher) present() []*matched {
	var out []*matched
	for _, id := range m.order {
		if ma := m.args[id]; ma.explicit {
			out = append(out, ma)
		}
	}
	return out
}

type parseState struct {
	opt *arg // an option waiting for its value
	pos *arg // a positional that takes more values
}

// getMatches parses args[i:] for c into m: its own arguments, then its subcommand's, then the
// defaults, then the checks, in clap's order, so the error the Rust build gave first is the one
// given here.
func getMatches(c *cmd, m *matcher, args []string, i int) error {
	if err := parse(c, m, args, i); err != nil {
		return err
	}
	if err := resolvePending(c, m); err != nil {
		return err
	}
	for _, a := range c.args {
		if _, ok := m.args[a.ID]; ok || a.Default == nil {
			continue
		}
		if err := react(c, m, a, identLong, []string{*a.Default}, false); err != nil {
			return err
		}
	}
	return validate(c, m)
}

func parse(c *cmd, m *matcher, args []string, i int) error {
	var state parseState
	pos := 1
	validArgFound := false
	trailing := false
	sub := ""
	for i < len(args) {
		raw := args[i]
		i++
		if !trailing {
			if state.opt == nil && state.pos == nil {
				if s := possibleSub(c, raw, validArgFound); s != nil {
					if s.isHelpCmd {
						return helpCommand(c, args[i:])
					}
					sub = s.name
					break
				}
			}
			switch {
			case raw == "--":
				trailing = true
				continue
			case strings.HasPrefix(raw, "--"):
				next, err := parseLong(c, m, raw[2:], &validArgFound)
				if err != nil {
					return err
				}
				state = next
				continue
			case strings.HasPrefix(raw, "-") && raw != "-":
				next, err := parseShort(c, m, raw[1:], &validArgFound)
				if err != nil {
					return err
				}
				state = next
				continue
			}
			if a := state.opt; a != nil {
				m.pending.raw = append(m.pending.raw, raw)
				if a.max == unbounded || len(m.pending.raw) < a.max {
					state = parseState{opt: a}
				} else {
					state = parseState{}
				}
				continue
			}
		}
		a := c.positional(pos)
		if a == nil {
			_ = resolvePending(c, m)
			return matchArgError(c, m, raw, validArgFound, trailing)
		}
		if m.pending == nil || m.pending.arg != a || !a.multiple() {
			if err := resolvePending(c, m); err != nil {
				return err
			}
		}
		if m.pending == nil {
			m.pending = &pendingArg{arg: a, ident: identIndex}
		}
		m.pending.raw = append(m.pending.raw, raw)
		if a.multiple() {
			state = parseState{pos: a}
		} else {
			pos++
			state = parseState{}
		}
		validArgFound = true
	}
	if sub == "" {
		return nil
	}
	s := c.findSub(sub)
	sm := newMatcher()
	if err := getMatches(s, sm, args, i); err != nil {
		return err
	}
	m.sub, m.subName = sm, s.name
	return nil
}

func possibleSub(c *cmd, raw string, validArgFound bool) *cmd {
	if !utf8.ValidString(raw) || (c.argsConflictWithSubs && validArgFound) {
		return nil
	}
	return c.findSub(raw)
}

// parseLong handles --name and --name=value.
func parseLong(c *cmd, m *matcher, rest string, validArgFound *bool) (parseState, error) {
	name, value, hasValue := strings.Cut(rest, "=")
	var a *arg
	if utf8.ValidString(name) {
		a = c.findLong(name)
	}
	if a == nil {
		_ = resolvePending(c, m)
		return parseState{}, usageError(fmt.Sprintf("unexpected argument '--%s' found", lossy(name)))
	}
	*validArgFound = true
	if a.takesValue() {
		return parseOptValue(c, m, a, identLong, value, hasValue)
	}
	if hasValue {
		_ = resolvePending(c, m)
		return parseState{}, usageError(fmt.Sprintf(
			"unexpected value '%s' for '%s' found; no more were expected", lossy(value), a))
	}
	return parseState{}, react(c, m, a, identLong, nil, true)
}

// parseShort handles -x, a cluster such as -hV, and -xVALUE.
func parseShort(c *cmd, m *matcher, rest string, validArgFound *bool) (parseState, error) {
	valid, invalid := splitValid(rest)
	for j, r := range valid {
		a := c.findShort(r)
		if a == nil {
			_ = resolvePending(c, m)
			return parseState{}, usageError(fmt.Sprintf("unexpected argument '-%c' found", r))
		}
		*validArgFound = true
		if !a.takesValue() {
			if err := react(c, m, a, identShort, nil, true); err != nil {
				return parseState{}, err
			}
			continue
		}
		value := valid[j+utf8.RuneLen(r):] + invalid
		value, hasEq := strings.CutPrefix(value, "=")
		return parseOptValue(c, m, a, identShort, value, hasEq || value != "")
	}
	if invalid != "" {
		_ = resolvePending(c, m)
		return parseState{}, usageError(fmt.Sprintf("unexpected argument '-%s' found", lossy(invalid)))
	}
	return parseState{}, nil
}

func parseOptValue(c *cmd, m *matcher, a *arg, id ident, value string, attached bool) (parseState, error) {
	if attached {
		return parseState{}, react(c, m, a, id, []string{value}, true)
	}
	if err := resolvePending(c, m); err != nil {
		return parseState{}, err
	}
	m.pending = &pendingArg{arg: a, ident: id}
	return parseState{opt: a}, nil
}

func resolvePending(c *cmd, m *matcher) error {
	p := m.pending
	if p == nil {
		return nil
	}
	m.pending = nil
	return react(c, m, p.arg, p.ident, p.raw, true)
}

// react stores what was found for a, or ends the parse for -h and -V. Values from the command
// line are explicit; defaults are not.
func react(c *cmd, m *matcher, a *arg, id ident, raw []string, explicit bool) error {
	if err := resolvePending(c, m); err != nil {
		return err
	}
	if explicit {
		if err := checkCount(a, raw); err != nil {
			return err
		}
	}
	switch a.action {
	case actHelp:
		return &Error{Kind: KindHelp, Text: c.help(id != identShort)}
	case actVersion:
		return &Error{Kind: KindVersion, Text: c.name + " " + c.version + "\n"}
	case actSetTrue:
		if len(raw) == 0 {
			raw = []string{"true"}
		}
		fallthrough
	case actSet:
		if m.remove(a.ID) {
			return usageError(fmt.Sprintf("the argument '%s' cannot be used multiple times", a))
		}
	}
	ma := m.start(a, explicit)
	for _, r := range raw {
		v, err := a.value(r)
		if err != nil {
			return err
		}
		ma.vals = append(ma.vals, v)
	}
	return nil
}

// checkCount is clap's verify_num_args.
func checkCount(a *arg, raw []string) error {
	n := len(raw)
	switch {
	case a.min > 0 && n == 0:
		return invalidValue(a, "")
	case a.min == a.max && n != a.min:
		were := " was provided"
		if n > 1 {
			were = " were provided"
		}
		return usageError(fmt.Sprintf("%d values required for '%s' but %d%s", a.min, a, n, were))
	case n < a.min:
		were := " was provided"
		if n > 1 {
			were = " were provided"
		}
		return usageError(fmt.Sprintf("%d values required by '%s'; only %d%s", a.min, a, n, were))
	case a.max != unbounded && a.max < n:
		return usageError(fmt.Sprintf(
			"unexpected value '%s' for '%s' found; no more were expected", lossy(raw[n-1]), a))
	}
	return nil
}

func invalidValue(a *arg, v string) *Error {
	if v == "" {
		return usageError(fmt.Sprintf("a value is required for '%s' but none was supplied", a))
	}
	return usageError(fmt.Sprintf("invalid value '%s' for '%s'", v, a))
}

const invalidUTF8 = "invalid UTF-8 was detected in one or more arguments"

// value runs a's value parser on one value.
func (a *arg) value(raw string) (any, error) {
	switch {
	case a.action == actSetTrue:
		return raw == "true", nil
	case a.Path:
		if raw == "" {
			return nil, invalidValue(a, "")
		}
		return raw, nil
	case len(a.Values) > 0:
		if !slices.Contains(a.Values, raw) {
			return nil, invalidValue(a, lossy(raw))
		}
		return raw, nil
	case !utf8.ValidString(raw):
		return nil, usageError(invalidUTF8)
	case a.Parse != nil:
		v, err := a.Parse(raw)
		if err != nil {
			return nil, usageError(fmt.Sprintf("invalid value '%s' for '%s': %v", raw, a, err))
		}
		return v, nil
	}
	return raw, nil
}

// matchArgError is the error for a word that no positional takes.
func matchArgError(c *cmd, m *matcher, raw string, validArgFound, trailing bool) error {
	shown := lossy(raw)
	if trailing && possibleSub(c, raw, validArgFound) != nil {
		return usageError(fmt.Sprintf("unexpected argument '%s' found", shown))
	}
	if len(c.subs) > 0 {
		if c.argsConflictWithSubs && validArgFound {
			var others []string
			for _, id := range m.order {
				others = append(others, m.args[id].arg.String())
			}
			return conflictError(fmt.Sprintf("the subcommand '%s' cannot be used with", shown), others)
		}
		// clap also suggests a similar subcommand here; the first line is the same either way.
		// A command with subcommands has no positionals (see Check), so the word must be one.
		return usageError(fmt.Sprintf("unrecognized subcommand '%s'", shown))
	}
	return usageError(fmt.Sprintf("unexpected argument '%s' found", shown))
}

func conflictError(head string, others []string) *Error {
	switch len(others) {
	case 0:
		return usageError(head + " one or more of the other specified arguments")
	case 1:
		return usageError(fmt.Sprintf("%s '%s'", head, others[0]))
	}
	return usageError(head + ":")
}

// helpCommand is `help [COMMAND]...`: the long help of the command the words name.
func helpCommand(c *cmd, names []string) error {
	for _, name := range names {
		var s *cmd
		if utf8.ValidString(name) {
			s = c.findSub(name)
		}
		if s == nil {
			return usageError(fmt.Sprintf("unrecognized subcommand '%s'", lossy(name)))
		}
		c = s
	}
	return &Error{Kind: KindHelp, Text: c.help(true)}
}

// ---- checks after parsing, after clap_builder's parser/validator.rs ----

func validate(c *cmd, m *matcher) error {
	if m.sub == nil && c.subRequired {
		if len(m.present()) == 0 {
			return &Error{Kind: KindHelpOnMissing, Text: c.help(false)}
		}
		return usageError(fmt.Sprintf("'%s' requires a subcommand but one was not provided", c.binName))
	}
	present := m.present()
	for _, ma := range present {
		if others := conflicts(c, present, ma.arg); len(others) > 0 {
			var names []string
			for _, o := range others {
				names = append(names, o.String())
			}
			return conflictError(fmt.Sprintf("the argument '%s' cannot be used with", ma.arg), names)
		}
	}
	var required []string
	for _, a := range c.args {
		if a.Required {
			required = append(required, a.ID)
		}
	}
	for _, ma := range present {
		required = append(required, c.unrollRequires(ma.arg.ID)...)
	}
	missing := false
	for _, id := range required {
		if a := c.find(id); a != nil && !m.explicit(id) && len(conflicts(c, present, a)) == 0 {
			missing = true
		}
	}
	for _, a := range c.args {
		if len(a.RequiredUnless) > 0 && !m.explicit(a.ID) &&
			!slices.ContainsFunc(a.RequiredUnless, m.explicit) {
			missing = true
		}
	}
	if missing {
		return usageError("the following required arguments were not provided:")
	}
	return nil
}

// conflicts lists the given arguments that a conflicts with, in either direction.
func conflicts(c *cmd, present []*matched, a *arg) []*arg {
	var out []*arg
	for _, o := range present {
		if o.arg.ID == a.ID || slices.Contains(out, o.arg) {
			continue
		}
		if slices.Contains(a.Conflicts, o.arg.ID) || slices.Contains(o.arg.Conflicts, a.ID) {
			out = append(out, o.arg)
		}
	}
	return out
}

// unrollRequires lists what id requires, and what those require in turn.
func (c *cmd) unrollRequires(id string) []string {
	var out, seen []string
	todo := []string{id}
	for len(todo) > 0 {
		next := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if slices.Contains(seen, next) {
			continue
		}
		seen = append(seen, next)
		a := c.find(next)
		if a == nil {
			continue
		}
		for _, r := range a.Requires {
			if req := c.find(r); req != nil && len(req.Requires) > 0 {
				todo = append(todo, r)
			}
			out = append(out, r)
		}
	}
	return out
}

// ---- checks on the tree ----

// Check reports what makes root a tree clap would refuse to build (Command::debug_assert), and
// what this parser does not support. The command line runs it in a test.
func Check(root *Command) error {
	var errs []error
	checkCmd(root, true, nil, root.Name, &errs)
	return errors.Join(errs...)
}

func checkCmd(c *Command, isRoot bool, globals []Arg, path string, errs *[]error) {
	fail := func(format string, args ...any) {
		*errs = append(*errs, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
	}
	if c.About == "" {
		fail("no about")
	}
	all := slices.Clone(c.Args)
	for _, g := range globals {
		if !slices.ContainsFunc(all, func(a Arg) bool { return a.ID == g.ID }) {
			all = append(all, g)
		}
	}
	ids, longs := map[string]bool{"help": true}, map[string]bool{"help": true}
	shorts := map[rune]bool{'h': true}
	if isRoot {
		ids["version"], longs["version"], shorts['V'] = true, true, true
	}
	// A global flag comes down to every subcommand that has no argument of its ID, and there its
	// names are taken as clap's debug_assert saw them.
	for _, g := range globals {
		if !slices.ContainsFunc(c.Args, func(a Arg) bool { return a.ID == g.ID }) {
			longs[g.Long] = true
			if g.Alias != "" {
				longs[g.Alias] = true
			}
			if g.Short != 0 {
				shorts[g.Short] = true
			}
		}
	}
	optionalPos := false
	for _, a := range c.Args {
		if a.ID == "" || ids[a.ID] {
			fail("argument id %q is empty or used twice", a.ID)
		}
		ids[a.ID] = true
		if a.Positional {
			if a.Long != "" || a.Short != 0 || a.Alias != "" || a.Flag || a.Global {
				fail("positional %q has flag settings", a.ID)
			}
			if a.Required && optionalPos {
				fail("required positional %q comes after an optional one", a.ID)
			}
			optionalPos = optionalPos || !a.Required
			if len(c.Subs) > 0 {
				fail("positional %q beside subcommands", a.ID)
			}
			continue
		}
		if a.Long == "" {
			fail("flag %q has no long name", a.ID)
		}
		for _, l := range []string{a.Long, a.Alias} {
			if l != "" && longs[l] {
				fail("--%s is used twice", l)
			}
			longs[l] = true
		}
		if a.Short != 0 {
			if shorts[a.Short] {
				fail("-%c is used twice", a.Short)
			}
			shorts[a.Short] = true
		}
		if a.Flag && (a.Required || a.Default != nil || a.Multiple || a.Parse != nil || len(a.Values) > 0 || a.Path) {
			fail("flag %q has value settings", a.ID)
		}
	}
	for _, a := range c.Args {
		if a.Required && (a.Default != nil || len(a.RequiredUnless) > 0) {
			fail("required %q has a default or a condition", a.ID)
		}
		if a.Default != nil && len(a.Values) > 0 && !slices.Contains(a.Values, *a.Default) {
			fail("default of %q is not one of its values", a.ID)
		}
		for _, list := range [][]string{a.Conflicts, a.Requires, a.RequiredUnless} {
			for _, id := range list {
				if id == a.ID || !slices.ContainsFunc(all, func(o Arg) bool { return o.ID == id }) {
					fail("%q names an unknown argument %q", a.ID, id)
				}
			}
		}
	}
	if (c.SubRequired || c.ArgsConflictWithSubs) && len(c.Subs) == 0 {
		fail("subcommand settings without subcommands")
	}
	names := map[string]bool{"help": true}
	for _, s := range c.Subs {
		for _, n := range append([]string{s.Name}, s.Aliases...) {
			if n == "" || names[n] {
				fail("subcommand name %q is empty or used twice", n)
			}
			names[n] = true
		}
	}
	for _, a := range c.Args {
		if a.Global {
			globals = append(globals, a)
		}
	}
	for _, s := range c.Subs {
		checkCmd(s, false, globals, path+" "+s.Name, errs)
	}
}

// ---- bytes that are not UTF-8 ----

// splitValid splits s at its first byte that is not UTF-8.
func splitValid(s string) (valid, rest string) {
	for i, r := range s {
		if r == utf8.RuneError {
			if _, n := utf8.DecodeRuneInString(s[i:]); n == 1 {
				return s[:i], s[i:]
			}
		}
	}
	return s, ""
}

// lossy is Rust's String::from_utf8_lossy: each maximal invalid subpart becomes one U+FFFD.
func lossy(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r != utf8.RuneError || n > 1 {
			b.WriteString(s[i : i+n])
			i += n
			continue
		}
		b.WriteRune(utf8.RuneError)
		i += invalidSubpart(s[i:])
	}
	return b.String()
}

// invalidSubpart is the length of the invalid sequence at the start of s: the longest prefix of
// a well-formed sequence, or one byte (Unicode's "maximal subpart").
func invalidSubpart(s string) int {
	lo, hi := byte(0x80), byte(0xBF)
	var need int
	switch c := s[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c == 0xED:
		need, hi = 2, 0x9F
	case c >= 0xE1 && c <= 0xEF:
		need = 2
	case c == 0xF0:
		need, lo = 3, 0x90
	case c == 0xF4:
		need, hi = 3, 0x8F
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	default:
		return 1
	}
	n := 1
	for k := 0; k < need && n < len(s); k++ {
		b := s[n]
		if b < lo || b > hi {
			return n
		}
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}
