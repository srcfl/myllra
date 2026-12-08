package cli

import (
	"context"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// Wait is myllra wait (cli/wait.rs).
func Wait(ctx context.Context, r *cmdenv.Run, a WaitArgs) (cmdenv.Outcome, error) {
	panic("not ported: services")
}

// Listen is myllra listen: the stream, one message at a time, until stopped.
func Listen(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) {
	panic("not ported: services")
}

// ClaudeChannel is myllra claude-channel: an MCP server on standard input and output that pushes
// the stream into Claude Code as channel notifications (cli/claude_channel.rs).
func ClaudeChannel(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) {
	panic("not ported: services")
}
