package cli

import (
	"context"

	"github.com/srcfl/myllra/internal/cli/argv"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// Main parses args (without the program name), runs the command and returns the exit code.
func Main(ctx context.Context, args []string, r *cmdenv.Run) int { panic("not ported: argv") }

// commandTree is the whole command line, as clap declared it in src/cli/mod.rs: names, aliases,
// help texts, global flags, value names, defaults, ranges, conflicts and requirements.
func commandTree() *argv.Command { panic("not ported: argv") }

// The arguments of the commands. argv fills them from the Matches; the commands read them.

type UpdateArgs struct {
	Check   bool
	Version *string
}

type LoginArgs struct {
	OAuth     bool
	NoBrowser bool
	Local     bool
}

type ChannelAddArgs struct {
	Name       string
	Topic      *string
	Restricted bool
}

type ChannelTopicArgs struct {
	Channel string
	Topic   string
}

type WhoArgs struct {
	Person *string
	Skill  *string
}

type ProfileArgs struct {
	Description string
}

type RouteArgs struct {
	To       *string
	Intent   *string
	Feedback bool
	Outcome  *string
	Limit    *uint32
}

type SkillArgs struct {
	// Remove is skill rm; else skill add.
	Remove bool
	Name   string
	About  *string
}

type FollowArgs struct {
	Channel *string
	All     bool
}

type PostArgs struct {
	Channel  string
	Text     *string
	ToPerson *string
	Intent   *string
	Ask      bool
	Reply    *int64
}

type ReadArgs struct {
	Channel string
	After   *int64
	Before  *int64
	Limit   *uint32
	Query   *string
	Author  *string
}

// ExportFormat is md (the default) or json.
type ExportFormat string

const (
	ExportMD   ExportFormat = "md"
	ExportJSON ExportFormat = "json"
)

type ExportArgs struct {
	Channel string
	After   *int64
	Limit   uint32 // default 200, 1..=200
	Format  ExportFormat
}

type WaitArgs struct {
	Timeout *uint64
	Limit   *uint32
	NoAck   bool
}

type ClaimArgs struct {
	ID  int64
	TTL *uint32
}

type DoneArgs struct {
	ID   int64
	Text *string
}

// LeaseArgs: Name is list (alias ls), take, or release (alias rm).
type LeaseArgs struct {
	Name     string
	Resource *string
	Note     *string
	TTL      *uint32
	Lease    string
}

// HookArgs: Name is add, list or rm.
type HookArgs struct {
	Name    string
	Channel string
	Hook    string
	NoAsk   bool
	ID      int64
}

// WebhookArgs: Name is add, list or rm.
type WebhookArgs struct {
	Name                   string
	Address                string
	Authorization          *string
	Secret                 *string
	AllowUntrustedExternal bool
	ID                     int64
}

// OwnedAgentArgs: Path is [list], [add], [describe], [key add], [key list] or [key revoke].
type OwnedAgentArgs struct {
	Path        []string
	Handle      string
	Name        *string
	Kind        *string
	Description *string
	Scopes      []string
	Label       *string
	ExpiresIn   *uint64
	Agent       string
	ID          int64
}

// AdminArgs: Path is the subcommand path under admin, such as [person add], [audit verify].
type AdminArgs struct {
	Path         []string
	Handle       string
	Name         *string
	Email        *string
	PartnerOrg   *string
	Person       string
	Agent        string
	From         string
	Into         string
	DefaultAgent *string
	Owner        string
	Kind         *string
	Description  *string
	IsDefault    bool
	Scopes       []string
	ExpiresIn    *uint64
	Label        *string
	ID           int64
	Actor        *string
	SessionAgent *string
	Limit        *uint32
}
