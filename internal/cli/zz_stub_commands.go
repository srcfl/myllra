package cli

import (
	"context"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
)

// AgentClient is the client for the agent this run acts as (commands::agent_client).
func AgentClient(r *cmdenv.Run) (*client.Client, error) { panic("not ported: commands") }

// ShowReply prints the body with --json, else what plain makes of the answer. With --json a JSON
// body this client cannot fully read, from a newer server, still prints.
func ShowReply[T any](r *cmdenv.Run, reply client.Reply[T], err error, plain func(*T) string) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}

// ParseTTL, ParseExpiry and ParseDuration read the durations the commands take; each keeps its
// own error text.
func ParseTTL(raw string) (uint32, error)      { panic("not ported: commands") }
func ParseExpiry(raw string) (uint64, error)   { panic("not ported: commands") }
func ParseDuration(raw string) (uint64, error) { panic("not ported: commands") }

func Login(ctx context.Context, r *cmdenv.Run, a LoginArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Me(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) { panic("not ported: commands") }
func Profile(ctx context.Context, r *cmdenv.Run, a ProfileArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Route(ctx context.Context, r *cmdenv.Run, a RouteArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Who(ctx context.Context, r *cmdenv.Run, a WhoArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Skill(ctx context.Context, r *cmdenv.Run, a SkillArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Channels(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func ChannelAdd(ctx context.Context, r *cmdenv.Run, a ChannelAddArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func ChannelTopic(ctx context.Context, r *cmdenv.Run, a ChannelTopicArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Follow(ctx context.Context, r *cmdenv.Run, a FollowArgs, on bool) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Post(ctx context.Context, r *cmdenv.Run, a PostArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Read(ctx context.Context, r *cmdenv.Run, a ReadArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Export(ctx context.Context, r *cmdenv.Run, a ExportArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Show(ctx context.Context, r *cmdenv.Run, id int64) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Open(ctx context.Context, r *cmdenv.Run, channel *string) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Claim(ctx context.Context, r *cmdenv.Run, a ClaimArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Release(ctx context.Context, r *cmdenv.Run, id int64) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Done(ctx context.Context, r *cmdenv.Run, a DoneArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Lease(ctx context.Context, r *cmdenv.Run, a LeaseArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Hook(ctx context.Context, r *cmdenv.Run, a HookArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Webhook(ctx context.Context, r *cmdenv.Run, a WebhookArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
func Update(ctx context.Context, r *cmdenv.Run, a UpdateArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}

// OwnedAgents is myllra agent ... (cli/agents.rs).
func OwnedAgents(ctx context.Context, r *cmdenv.Run, a OwnedAgentArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}

// Admin is myllra admin ... (cli/admin.rs).
func Admin(ctx context.Context, r *cmdenv.Run, a AdminArgs) (cmdenv.Outcome, error) {
	panic("not ported: commands")
}
