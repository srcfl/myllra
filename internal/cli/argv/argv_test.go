package argv

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// The help and errors of Myllra's own tree are checked byte for byte against the Rust build in
// package cli; these tests hold the parser to clap's rules on a small tree of its own.

func ptr(s string) *string { return &s }

func testTree() *Command {
	return &Command{
		Name:        "tool",
		About:       "A tool",
		SubRequired: true,
		Args: []Arg{
			{ID: "url", Long: "url", ValueName: "URL", Global: true, Help: "The server"},
			{ID: "json", Long: "json", Flag: true, Global: true, Help: "Print JSON"},
		},
		Subs: []*Command{
			{Name: "get", Aliases: []string{"g"}, About: "Get one", Args: []Arg{
				{ID: "id", Positional: true, Required: true, ValueName: "ID", Parse: Int64},
				{ID: "limit", Long: "limit", ValueName: "N", Parse: Uint32In(1, 10), Help: "At most this many"},
				{ID: "format", Long: "format", ValueName: "FORMAT", Values: []string{"md", "json"}, Default: ptr("md")},
				{ID: "tag", Long: "tag", ValueName: "TAG", Multiple: true},
				{ID: "verbose", Long: "verbose", Short: 'v', Flag: true},
				{ID: "level", Long: "level", Short: 'l', ValueName: "LEVEL"},
			}},
			{Name: "pick", About: "Pick one or all", Args: []Arg{
				{ID: "name", Positional: true, ValueName: "NAME", RequiredUnless: []string{"all"}, Conflicts: []string{"all"}},
				{ID: "all", Long: "all", Flag: true, Help: "Every one"},
				{ID: "why", Long: "why", ValueName: "WHY", Requires: []string{"all"}},
			}},
			{Name: "group", About: "A group", SubRequired: true, Subs: []*Command{
				{Name: "leaf", About: "A leaf", Args: []Arg{{ID: "url", Long: "url", ValueName: "URL"}}},
			}},
		},
	}
}

func mustParse(t *testing.T, args ...string) *Matches {
	t.Helper()
	m, err := Parse(testTree(), "1.2.3", args)
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	return m
}

func parseErr(t *testing.T, args ...string) *Error {
	t.Helper()
	_, err := Parse(testTree(), "1.2.3", args)
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("%q: want an *Error, got %v", args, err)
	}
	return e
}

func TestTheTestTreeIsWellFormed(t *testing.T) {
	if err := Check(testTree()); err != nil {
		t.Fatal(err)
	}
}

func TestValuesAndPath(t *testing.T) {
	m := mustParse(t, "g", "5", "--tag", "a", "--tag=b", "-vl", "3")
	if !slices.Equal(m.Path, []string{"get"}) {
		t.Errorf("path %q: an alias gives the subcommand's own name", m.Path)
	}
	if v, _ := Get[int64](m, "id"); v != 5 {
		t.Errorf("id %d", v)
	}
	if got := All[string](m, "tag"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("tags %q", got)
	}
	if !m.Flag("verbose") || *Opt[string](m, "level") != "3" {
		t.Errorf("short cluster: verbose %v level %v", m.Flag("verbose"), Opt[string](m, "level"))
	}
	if f, _ := Get[string](m, "format"); f != "md" {
		t.Errorf("format %q, want the default", f)
	}
	if Opt[uint32](m, "limit") != nil || m.Flag("json") || m.Has("url") {
		t.Error("arguments not given have values")
	}
}

func TestRepeatableOptionsTakeOneValueEach(t *testing.T) {
	root := &Command{Name: "tool", Args: []Arg{
		{ID: "tag", Long: "tag", Multiple: true},
		{ID: "files", Positional: true, Multiple: true, ValueName: "FILE"},
	}}
	m, err := Parse(root, "", []string{"--tag", "a", "one", "two", "--tag=b", "three"})
	if err != nil {
		t.Fatal(err)
	}
	if got := All[string](m, "tag"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("tags: %q", got)
	}
	if got := All[string](m, "files"); !slices.Equal(got, []string{"one", "two", "three"}) {
		t.Errorf("files: %q", got)
	}
	if _, err := Parse(root, "", []string{"--tag", "a", "--tag"}); err == nil || !strings.Contains(err.Error(), "a value is required") {
		t.Errorf("missing value: %v", err)
	}
	if _, err := Parse(root, "", []string{"--help"}); err == nil || !strings.Contains(err.Error(), "[FILE]...") {
		t.Errorf("repeatable positional in help: %v", err)
	}
}

func TestGlobalFlagsComeFromAnyLevelAndTheDeepestWins(t *testing.T) {
	// A pending value takes the next word even if it names a subcommand.
	for _, name := range []string{"get", "help", "group"} {
		m := mustParse(t, "--url", name, "group", "leaf")
		if got, _ := Get[string](m, "url"); got != name || !slices.Equal(m.Path, []string{"group", "leaf"}) {
			t.Errorf("value %q: %v", name, m)
		}
	}
	m := mustParse(t, "--url", "a", "--json", "get", "1")
	if *Opt[string](m, "url") != "a" || !m.Flag("json") {
		t.Errorf("globals before the subcommand: %v", m.Values)
	}
	m = mustParse(t, "--url", "a", "get", "1", "--url", "b")
	if *Opt[string](m, "url") != "b" {
		t.Errorf("url %q, want the subcommand's", *Opt[string](m, "url"))
	}
	if e := parseErr(t, "get", "1", "--json", "--json"); e.Text != "the argument '--json' cannot be used multiple times" {
		t.Errorf("%q", e.Text)
	}
	if m := mustParse(t, "group", "leaf", "--json"); !m.Flag("json") || !slices.Equal(m.Path, []string{"group", "leaf"}) {
		t.Errorf("a global comes down every level: %v %v", m.Path, m.Values)
	}
	// leaf's own --url is not the global, yet its value is what url reads: clap filled a global
	// from any argument of the same ID further down, which is why Myllra's tree must have none.
	if m := mustParse(t, "--url", "a", "group", "leaf", "--url", "b"); *Opt[string](m, "url") != "b" {
		t.Errorf("url %q", *Opt[string](m, "url"))
	}
}

func TestDoubleDashAndValuesThatLookLikeFlags(t *testing.T) {
	if v, _ := Get[int64](mustParse(t, "get", "--", "-5"), "id"); v != -5 {
		t.Errorf("after --, -5 is a value: %d", v)
	}
	for _, value := range []string{"--level=-x", "-l-x", "-l=-x"} {
		if got := *Opt[string](mustParse(t, "get", "1", value), "level"); got != "-x" {
			t.Errorf("%s: %q", value, got)
		}
	}
	if got := *Opt[string](mustParse(t, "get", "1", "--level", "-"), "level"); got != "-" {
		t.Errorf("a lone - is a value: %q", got)
	}
	for _, c := range []struct{ args, want string }{
		// A word that starts with - is a flag even where a value is due; an unknown one is the
		// error, a known one leaves the option without its value.
		{"get 1 --level -x", "unexpected argument '-x' found"},
		{"get 1 --level -v", "a value is required for '--level <LEVEL>' but none was supplied"},
		{"get 1 --level --json", "a value is required for '--level <LEVEL>' but none was supplied"},
		{"get -5", "unexpected argument '-5' found"},
		{"get 1 --verbose=1", "unexpected value '1' for '--verbose' found; no more were expected"},
		{"get 1 --level", "a value is required for '--level <LEVEL>' but none was supplied"},
		{"get 1 --nope", "unexpected argument '--nope' found"},
		{"get 1 2", "unexpected argument '2' found"},
		{"nope", "unrecognized subcommand 'nope'"},
	} {
		if e := parseErr(t, strings.Fields(c.args)...); e.Kind != KindError || e.Text != c.want {
			t.Errorf("%s: %q, want %q", c.args, e.Text, c.want)
		}
	}
}

func TestValueErrors(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"get", "x"}, "invalid value 'x' for '<ID>': invalid digit found in string"},
		{[]string{"get", "1", "--limit", "11"}, "invalid value '11' for '--limit <N>': 11 is not in 1..=10"},
		{[]string{"get", "1", "--limit="}, "invalid value '' for '--limit <N>': cannot parse integer from empty string"},
		{[]string{"get", "1", "--format", "xml"}, "invalid value 'xml' for '--format <FORMAT>'"},
		{[]string{"get", "1", "--format="}, "a value is required for '--format <FORMAT>' but none was supplied"},
		{[]string{"get", "1", "--tag", "a\xffb"}, "invalid UTF-8 was detected in one or more arguments"},
	} {
		if e := parseErr(t, c.args...); e.Text != c.want {
			t.Errorf("%q: %q, want %q", c.args, e.Text, c.want)
		}
	}
}

func TestConflictsAndRequirements(t *testing.T) {
	for _, c := range []struct{ args, want string }{
		{"pick x --all", "the argument '[NAME]' cannot be used with '--all'"},
		{"pick --all x", "the argument '--all' cannot be used with '[NAME]'"},
		{"pick", "the following required arguments were not provided:"},
		{"pick --why w", "the following required arguments were not provided:"},
		{"get", "the following required arguments were not provided:"},
		{"group --json", "'tool group' requires a subcommand but one was not provided"},
	} {
		if e := parseErr(t, strings.Fields(c.args)...); e.Kind != KindError || e.Text != c.want {
			t.Errorf("%s: %q, want %q", c.args, e.Text, c.want)
		}
	}
	if m := mustParse(t, "pick", "--all", "--why", "w"); !m.Flag("all") || *Opt[string](m, "why") != "w" {
		t.Errorf("%v", m.Values)
	}
	// --why requires --all, but --all conflicts with NAME, which is given: clap counts an argument
	// that conflicts with one given as not missing.
	if m := mustParse(t, "pick", "x", "--why", "w"); m.Flag("all") || *Opt[string](m, "name") != "x" {
		t.Errorf("%v", m.Values)
	}
}

func TestHelpAndVersion(t *testing.T) {
	e := parseErr(t, "group")
	if e.Kind != KindHelpOnMissing || !strings.HasPrefix(e.Text, "A group\n\nUsage: tool group [OPTIONS] <COMMAND>\n") {
		t.Errorf("a missing subcommand shows the help: %d %q", e.Kind, e.Text)
	}
	for _, args := range [][]string{{"help", "get"}, {"get", "--help"}, {"get", "-h"}, {"help", "g"}} {
		e := parseErr(t, args...)
		if e.Kind != KindHelp || !strings.HasPrefix(e.Text, "Get one\n\nUsage: tool get [OPTIONS] <ID>\n") {
			t.Errorf("%q: %d %q", args, e.Kind, e.Text)
		}
	}
	if e := parseErr(t, "help", "nope"); e.Kind != KindError || e.Text != "unrecognized subcommand 'nope'" {
		t.Errorf("%q", e.Text)
	}
	if e := parseErr(t, "--version"); e.Kind != KindVersion || e.Text != "tool 1.2.3\n" {
		t.Errorf("%d %q", e.Kind, e.Text)
	}
	if e := parseErr(t, "get", "--version"); e.Text != "unexpected argument '--version' found" {
		t.Errorf("--version is the root's only: %q", e.Text)
	}
}

// The flags of a section are sorted by display order, which counts up from 0 in each command,
// then by name; a global flag keeps the order it has where it was declared, so without a heading
// of their own the globals fall in among a subcommand's own flags.
func TestShortHelpLayout(t *testing.T) {
	want := "Get one\n" +
		"\n" +
		"Usage: tool get [OPTIONS] <ID>\n" +
		"\n" +
		"Arguments:\n" +
		"  <ID>  \n" +
		"\n" +
		"Options:\n" +
		"      --limit <N>        At most this many\n" +
		"      --url <URL>        The server\n" +
		"      --format <FORMAT>  [default: md] [possible values: md, json]\n" +
		"      --json             Print JSON\n" +
		"      --tag <TAG>        \n" +
		"  -v, --verbose          \n" +
		"  -l, --level <LEVEL>    \n" +
		"  -h, --help             Print help\n"
	if e := parseErr(t, "get", "-h"); e.Text != want {
		t.Errorf("got\n%s\nwant\n%s", e.Text, want)
	}
}

// When the help column starts past 40% of the 100 columns and a help text would run past them,
// clap puts every help text of the section on its own line.
func TestLongFlagsPutTheHelpOnTheNextLine(t *testing.T) {
	tree := &Command{Name: "tool", About: "A tool", Args: []Arg{
		{ID: "a", Long: "a-very-long-flag-name-that-takes-room", ValueName: "VALUE", Help: strings.Repeat("word ", 13) + "end"},
		{ID: "b", Long: "b", Flag: true, Help: "Short"},
	}}
	_, err := Parse(tree, "", []string{"-h"})
	want := "A tool\n" +
		"\n" +
		"Usage: tool [OPTIONS]\n" +
		"\n" +
		"Options:\n" +
		"      --a-very-long-flag-name-that-takes-room <VALUE>\n" +
		"          " + strings.Repeat("word ", 13) + "end\n" +
		"      --b\n" +
		"          Short\n" +
		"  -h, --help\n" +
		"          Print help\n"
	if err.(*Error).Text != want {
		t.Errorf("got\n%s\nwant\n%s", err.(*Error).Text, want)
	}
}

func TestCheckFindsMistakesInATree(t *testing.T) {
	tree := testTree()
	tree.Subs[0].Args = append(tree.Subs[0].Args,
		Arg{ID: "other", Long: "json", Flag: true},
		Arg{ID: "id", Long: "id2"},
		Arg{ID: "x", Long: "x", Conflicts: []string{"nobody"}},
	)
	tree.Subs[1].Subs = []*Command{{Name: "sub", About: "A sub"}}
	tree.Subs = append(tree.Subs, &Command{Name: "g", About: "Clashes with an alias"})
	err := Check(tree)
	for _, want := range []string{
		"tool get: --json is used twice",
		`tool get: argument id "id" is empty or used twice`,
		`tool get: "x" names an unknown argument "nobody"`,
		`tool pick: positional "name" beside subcommands`,
		`tool: subcommand name "g" is empty or used twice`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Check missed %q; said %v", want, err)
		}
	}
}

func TestRustIntegerParsing(t *testing.T) {
	const (
		digit = "invalid digit found in string"
		empty = "cannot parse integer from empty string"
		large = "number too large to fit in target type"
		small = "number too small to fit in target type"
	)
	for _, c := range []struct {
		parse func(string) (any, error)
		in    string
		want  any
	}{
		{Int64, "12", int64(12)},
		{Int64, "+12", int64(12)},
		{Int64, "-12", int64(-12)},
		{Int64, "007", int64(7)},
		{Int64, "", empty},
		{Int64, "+", digit},
		{Int64, "-", digit},
		{Int64, "+-1", digit},
		{Int64, " 1", digit},
		{Int64, "1_000", digit},
		{Int64, "9223372036854775807", int64(9223372036854775807)},
		{Int64, "9223372036854775808", large},
		{Int64, "-9223372036854775808", int64(-9223372036854775808)},
		{Int64, "-9223372036854775809", small},
		{Int64, "99999999999999999999x", large}, // the overflow comes before the bad digit
		{Int64, "1x99999999999999999999", digit},
		{Uint64, "18446744073709551615", uint64(18446744073709551615)},
		{Uint64, "18446744073709551616", large},
		{Uint64, "-1", digit},
		{Uint64, "+1", uint64(1)},
		{Uint32, "4294967295", uint32(4294967295)},
		{Uint32, "4294967296", "4294967296 is not in 0..=4294967295"},
		{Uint32, "-1", "-1 is not in 0..=4294967295"},
		{Uint32, "99999999999999999999", large},
		{Uint32In(1, 200), "0", "0 is not in 1..=200"},
		{Uint32In(1, 200), "200", uint32(200)},
	} {
		got, err := c.parse(c.in)
		if err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("%q: %v (%T), want %v (%T)", c.in, got, got, c.want, c.want)
		}
	}
}
