package cli

import (
	"context"
	"strings"
	"unicode"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/argv"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/keeper"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/version"
)

// Main parses args (without the program name), runs the command and returns the exit code.
//
// Help and version go to standard output with exit 0. Every other parse error is one line and
// exit 1, since exit 2 means a `wait` that timed out; a command with subcommands given none
// prints its help to standard error, also with exit 1.
func Main(ctx context.Context, args []string, r *cmdenv.Run) int {
	m, err := argv.Parse(commandTree(), version.Version, args)
	if err != nil {
		return usageError(r, err)
	}
	switch m.Path[0] {
	case "serve":
		return serverExit(r, server.Serve(ctx, r.Env))
	case "migrate":
		return serverExit(r, server.Migrate(ctx, r.Env))
	}
	r.Global = globalFlags(m)
	outcome, err := commands[m.Path[0]](ctx, r, m)
	if err != nil {
		r.Note("myllra: " + render.CleanLine(err.Error()))
		return 1
	}
	if outcome == cmdenv.TimedOut {
		return 2
	}
	return 0
}

func usageError(r *cmdenv.Run, err error) int {
	e, ok := err.(*argv.Error)
	if !ok {
		r.Note("myllra: " + err.Error() + "; see myllra --help")
		return 1
	}
	switch e.Kind {
	case argv.KindHelp, argv.KindVersion:
		_ = r.Emit(e.Text)
		return 0
	case argv.KindHelpOnMissing:
		r.Note(strings.TrimRightFunc(e.Text, unicode.IsSpace))
		return 1
	}
	r.Note("myllra: " + e.Text + "; see myllra --help")
	return 1
}

// serverExit ends myllra serve and myllra migrate: their errors are printed whole, the causes
// after colons, as anyhow's {:#} printed them.
func serverExit(r *cmdenv.Run, err error) int {
	if err != nil {
		r.Note("myllra: " + err.Error())
		return 1
	}
	return 0
}

func globalFlags(m *argv.Matches) cmdenv.Global {
	return cmdenv.Global{
		URL:      argv.Opt[string](m, "url"),
		Key:      argv.Opt[string](m, "key"),
		ActingAs: argv.Opt[string](m, "acting_as"),
		Session:  argv.Opt[string](m, "session"),
		JSON:     m.Flag("json"),
	}
}

// runner runs one command of the client from what the command line gave.
type runner func(ctx context.Context, r *cmdenv.Run, m *argv.Matches) (cmdenv.Outcome, error)

// with makes a runner of a command and the function that reads its arguments.
func with[A any](command func(context.Context, *cmdenv.Run, A) (cmdenv.Outcome, error), args func(*argv.Matches) A) runner {
	return func(ctx context.Context, r *cmdenv.Run, m *argv.Matches) (cmdenv.Outcome, error) {
		return command(ctx, r, args(m))
	}
}

// bare makes a runner of a command that takes no arguments.
func bare(command func(context.Context, *cmdenv.Run) (cmdenv.Outcome, error)) runner {
	return func(ctx context.Context, r *cmdenv.Run, _ *argv.Matches) (cmdenv.Outcome, error) {
		return command(ctx, r)
	}
}

// commands has a runner for each command of the tree but serve and migrate, by its name; the
// commands with subcommands read the rest of m.Path themselves.
var commands = map[string]runner{
	"login":          with(Login, loginArgs),
	"me":             bare(Me),
	"profile":        with(Profile, profileArgs),
	"who":            with(Who, whoArgs),
	"route":          with(Route, routeArgs),
	"skill":          with(Skill, skillArgs),
	"status":         with(Status, statusArgs),
	"channels":       bare(Channels),
	"channel":        channel,
	"follow":         with(followOn, followArgs),
	"unfollow":       with(followOff, followArgs),
	"post":           with(Post, postArgs),
	"read":           with(Read, readArgs),
	"export":         with(Export, exportArgs),
	"show":           with(Show, id),
	"attach":         with(Attach, attachArgs),
	"files":          with(Files, filesArgs),
	"file":           with(File, fileArgs),
	"open":           with(Open, channelArg),
	"wait":           with(Wait, waitArgs),
	"listen":         bare(Listen),
	"bridge":         with(bridge.RunCommand, daemonArgs),
	"claude-channel": bare(ClaudeChannel),
	"keeper":         with(keeper.RunCommand, daemonArgs),
	"claim":          with(Claim, claimArgs),
	"release":        with(Release, id),
	"done":           with(Done, doneArgs),
	"lease":          with(Lease, leaseArgs),
	"hook":           with(Hook, hookArgs),
	"webhook":        with(Webhook, webhookArgs),
	"agent":          with(OwnedAgents, ownedAgentArgs),
	"admin":          with(Admin, adminArgs),
	"update":         with(Update, updateArgs),
}

// channel is myllra channel: m.Path[1] is the subcommand's own name, also when its alias (ls)
// was typed.
func channel(ctx context.Context, r *cmdenv.Run, m *argv.Matches) (cmdenv.Outcome, error) {
	switch m.Path[1] {
	case "topic":
		return ChannelTopic(ctx, r, channelTopicArgs(m))
	case "list":
		return Channels(ctx, r)
	case "rm":
		return ChannelRemove(ctx, r, str(m, "channel"))
	case "retention":
		return ChannelRetention(ctx, r, str(m, "channel"), argv.Opt[uint32](m, "days"), m.Flag("default"))
	}
	return ChannelAdd(ctx, r, channelAddArgs(m))
}

func followOn(ctx context.Context, r *cmdenv.Run, a FollowArgs) (cmdenv.Outcome, error) {
	return Follow(ctx, r, a, true)
}

func followOff(ctx context.Context, r *cmdenv.Run, a FollowArgs) (cmdenv.Outcome, error) {
	return Follow(ctx, r, a, false)
}

// ---- what each command takes, read from the Matches by the IDs commandTree gave ----

func loginArgs(m *argv.Matches) LoginArgs {
	return LoginArgs{OAuth: m.Flag("oauth"), NoBrowser: m.Flag("no_browser"), Local: m.Flag("local")}
}

func profileArgs(m *argv.Matches) ProfileArgs {
	return ProfileArgs{Description: str(m, "description")}
}

func whoArgs(m *argv.Matches) WhoArgs {
	return WhoArgs{Person: optStr(m, "person"), Skill: optStr(m, "skill")}
}

func routeArgs(m *argv.Matches) RouteArgs {
	return RouteArgs{
		To:       optStr(m, "to"),
		Intent:   optStr(m, "intent"),
		Feedback: m.Flag("feedback"),
		Outcome:  optStr(m, "outcome"),
		Limit:    argv.Opt[uint32](m, "limit"),
	}
}

func skillArgs(m *argv.Matches) SkillArgs {
	return SkillArgs{Remove: m.Path[1] == "rm", Name: str(m, "name"), About: optStr(m, "about")}
}

func statusArgs(m *argv.Matches) StatusArgs {
	return StatusArgs{Text: optStr(m, "text"), For: argv.Opt[uint32](m, "for"), Clear: m.Flag("clear")}
}

func channelAddArgs(m *argv.Matches) ChannelAddArgs {
	return ChannelAddArgs{Name: str(m, "name"), Topic: optStr(m, "topic"), Restricted: m.Flag("restricted")}
}

func channelTopicArgs(m *argv.Matches) ChannelTopicArgs {
	return ChannelTopicArgs{Channel: str(m, "channel"), Topic: str(m, "topic")}
}

func followArgs(m *argv.Matches) FollowArgs {
	return FollowArgs{Channel: optStr(m, "channel"), All: m.Flag("all")}
}

func postArgs(m *argv.Matches) PostArgs {
	return PostArgs{
		Channel:  str(m, "channel"),
		Text:     optStr(m, "text"),
		ToPerson: optStr(m, "to_person"),
		Intent:   optStr(m, "intent"),
		Ask:      m.Flag("ask"),
		Reply:    argv.Opt[int64](m, "reply"),
		Attach:   argv.All[int64](m, "attach"),
	}
}

func attachArgs(m *argv.Matches) AttachArgs {
	return AttachArgs{Channel: str(m, "channel"), File: str(m, "file"), Name: optStr(m, "name")}
}

func filesArgs(m *argv.Matches) FilesArgs {
	return FilesArgs{Channel: str(m, "channel"), Before: argv.Opt[int64](m, "before"), Limit: argv.Opt[uint32](m, "limit")}
}

func fileArgs(m *argv.Matches) FileArgs {
	return FileArgs{Name: m.Path[1], ID: id(m), Output: optStr(m, "output")}
}

func readArgs(m *argv.Matches) ReadArgs {
	return ReadArgs{
		Channel: str(m, "channel"),
		After:   argv.Opt[int64](m, "after"),
		Before:  argv.Opt[int64](m, "before"),
		Limit:   argv.Opt[uint32](m, "limit"),
		Query:   optStr(m, "query"),
		Author:  optStr(m, "author"),
	}
}

// exportArgs: --limit and --format always hold a value, their default when not given.
func exportArgs(m *argv.Matches) ExportArgs {
	limit, _ := argv.Get[uint32](m, "limit")
	return ExportArgs{
		Channel: str(m, "channel"),
		After:   argv.Opt[int64](m, "after"),
		Limit:   limit,
		Format:  ExportFormat(str(m, "format")),
	}
}

func channelArg(m *argv.Matches) *string { return optStr(m, "channel") }

func waitArgs(m *argv.Matches) WaitArgs {
	return WaitArgs{
		Timeout: argv.Opt[uint64](m, "timeout"),
		Limit:   argv.Opt[uint32](m, "limit"),
		NoAck:   m.Flag("no_ack"),
	}
}

func claimArgs(m *argv.Matches) ClaimArgs {
	return ClaimArgs{ID: id(m), TTL: argv.Opt[uint32](m, "ttl")}
}

func doneArgs(m *argv.Matches) DoneArgs {
	return DoneArgs{ID: id(m), Text: optStr(m, "text")}
}

// leaseArgs: Name is the subcommand's own name, also when an alias (ls, rm) was typed.
func leaseArgs(m *argv.Matches) LeaseArgs {
	return LeaseArgs{
		Name:     m.Path[1],
		Resource: optStr(m, "resource"),
		Note:     optStr(m, "note"),
		TTL:      argv.Opt[uint32](m, "ttl"),
		Lease:    str(m, "lease"),
	}
}

func hookArgs(m *argv.Matches) HookArgs {
	return HookArgs{
		Name:        m.Path[1],
		Channel:     str(m, "channel"),
		Hook:        str(m, "name"),
		NoAsk:       m.Flag("no_ask"),
		ExpectEvery: argv.Opt[uint32](m, "expect_every"),
		QuietText:   argv.Opt[string](m, "quiet_text"),
		NoExpect:    m.Flag("no_expect"),
		ID:          id(m),
	}
}

func webhookArgs(m *argv.Matches) WebhookArgs {
	return WebhookArgs{
		Name:                   m.Path[1],
		Address:                str(m, "address"),
		Authorization:          optStr(m, "authorization"),
		Secret:                 optStr(m, "secret"),
		AllowUntrustedExternal: m.Flag("allow_untrusted_external"),
		ID:                     id(m),
	}
}

func ownedAgentArgs(m *argv.Matches) OwnedAgentArgs {
	return OwnedAgentArgs{
		Path:        m.Path[1:],
		Handle:      str(m, "handle"),
		NewHandle:   str(m, "new_handle"),
		Name:        optStr(m, "name"),
		Kind:        optStr(m, "kind"),
		Description: optStr(m, "description"),
		Scopes:      argv.All[string](m, "scopes"),
		Label:       optStr(m, "label"),
		ExpiresIn:   argv.Opt[uint64](m, "expires_in"),
		Agent:       str(m, "agent"),
		ID:          id(m),
	}
}

func adminArgs(m *argv.Matches) AdminArgs {
	a := AdminArgs{
		Path:         m.Path[1:],
		Handle:       str(m, "handle"),
		Name:         optStr(m, "name"),
		Email:        optStr(m, "email"),
		PartnerOrg:   optStr(m, "partner_org"),
		Person:       str(m, "person"),
		Agent:        str(m, "agent"),
		From:         str(m, "from"),
		Into:         str(m, "into"),
		DefaultAgent: optStr(m, "default_agent"),
		Owner:        str(m, "owner"),
		Kind:         optStr(m, "kind"),
		Description:  optStr(m, "description"),
		IsDefault:    m.Flag("is_default"),
		Scopes:       argv.All[string](m, "scopes"),
		ExpiresIn:    argv.Opt[uint64](m, "expires_in"),
		Label:        optStr(m, "label"),
		ID:           id(m),
		Actor:        optStr(m, "actor"),
		Limit:        argv.Opt[uint32](m, "limit"),
		Channel:      str(m, "channel"),
		Days:         argv.Opt[uint32](m, "days"),
		Default:      m.Flag("default"),
	}
	// admin sessions takes the agent as an optional filter; the others take one agent.
	if m.Path[1] == "sessions" {
		a.Agent, a.SessionAgent = "", optStr(m, "agent")
	}
	return a
}

func updateArgs(m *argv.Matches) UpdateArgs {
	return UpdateArgs{Check: m.Flag("check"), Version: optStr(m, "version")}
}

// daemonArgs is a subcommand of myllra bridge or myllra keeper.
func daemonArgs(m *argv.Matches) bridge.Command {
	return bridge.Command{
		Name:     m.Path[1],
		Config:   optStr(m, "config"),
		Force:    m.Flag("force"),
		Once:     m.Flag("once"),
		Label:    optStr(m, "label"),
		DryRun:   m.Flag("dry_run"),
		NoLoad:   m.Flag("no_load"),
		NoUnload: m.Flag("no_unload"),
	}
}

func str(m *argv.Matches, id string) string {
	s, _ := argv.Get[string](m, id)
	return s
}

func optStr(m *argv.Matches, id string) *string { return argv.Opt[string](m, id) }

// id is the message, key, hook or webhook id a command takes.
func id(m *argv.Matches) int64 {
	v, _ := argv.Get[int64](m, "id")
	return v
}
