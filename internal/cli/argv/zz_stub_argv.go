package argv

// Command is one node of the command tree.
type Command struct {
	Name     string
	Aliases  []string
	About    string
	LongHelp string
	Args     []Arg
	Subs     []*Command
	// SubRequired: a command with Subs that cannot run by itself.
	SubRequired bool
	// ArgsConflictWithSubs is clap's args_conflicts_with_subcommands.
	ArgsConflictWithSubs bool
}

// Arg is one flag or positional argument.
type Arg struct {
	// ID is the name the parsed value is found under.
	ID         string
	Long       string
	Short      rune
	Alias      string
	Positional bool
	ValueName  string
	Help       string
	Global     bool
	// Flag takes no value.
	Flag     bool
	Multiple bool
	Required bool
	Default  *string
	// Parse checks and converts a value; nil keeps it as a string.
	Parse          func(string) (any, error)
	Conflicts      []string
	Requires       []string
	RequiredUnless []string
}

// Matches is a parsed command line: the path of subcommands and the values found.
type Matches struct {
	Path   []string
	Values map[string][]any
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

// Error is a parse that did not give a command.
type Error struct {
	Kind Kind
	Text string
}

func (e *Error) Error() string { return e.Text }

// Parse parses args (without the program name) against root.
func Parse(root *Command, version string, args []string) (*Matches, error) {
	panic("not ported: argv")
}
