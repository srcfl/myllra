package cli

import (
	"context"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// ClaudeChannel is myllra claude-channel: an MCP server on standard input and output that pushes
// the stream into Claude Code as channel notifications (cli/claude_channel.rs).
func ClaudeChannel(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) {
	panic("not ported: services")
}
