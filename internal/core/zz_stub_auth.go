package core

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
)

// ---- actor.rs ----

// AdminTokenActor is the operator behind the admin token; client is what the request said about
// itself (auth.ClientFromHeaders).
func AdminTokenActor(client *string) Actor { panic("not ported: auth") }

// AgentActor is the agent behind c; its client is looked up from client_sessions when the entry
// is written.
func AgentActor(c *Caller) Actor { panic("not ported: auth") }

// PersonActor is a person in the portal or at Google sign-in.
func PersonActor(handle, name string) Actor { panic("not ported: auth") }

// SystemActor is the server itself, with no caller: a lease that ran out.
func SystemActor() Actor { panic("not ported: auth") }

// DescribeClient is one line for what a client reported: the command line's version
// (myllra/0.7.1) and the MCP client (Claude Code/2.1), joined by " · "; else the User-Agent.
func DescribeClient(userAgent, mcpName, mcpVersion, bridgeVersion *string) *string {
	panic("not ported: auth")
}

// WriteAudit appends one entry to the audit log naming actor; the hash chain's trigger takes
// it from there (migration 0016). detail is written as serde_json would write it
// (jsonx.MarshalSorted); a map[string]any is the usual shape.
func WriteAudit(ctx context.Context, q db.Querier, actor Actor, action, target string, detail any) error {
	panic("not ported: auth")
}

// ---- diagnostics.rs ----

const (
	MaxUserAgentChars  = 200
	MaxClientNameChars = 100
	MaxVersionChars    = 64
	MaxAdapterChars    = 64
)

// ClientInfo is what a request says about its client. Every text is cleaned by CleanText.
type ClientInfo struct {
	UserAgent     *string
	MCPName       *string
	MCPVersion    *string
	BridgeVersion *string
	BridgeAdapter *string
}

// ClientInfoFromInitialize reads the MCP clientInfo of an initialize call's params.
func ClientInfoFromInitialize(params *jsonx.Value) ClientInfo { panic("not ported: auth") }

// Over is info with what old knew filled in where info says nothing.
func (info ClientInfo) Over(old ClientInfo) ClientInfo { panic("not ported: auth") }

// CleanText turns control characters and bidi overrides into spaces, collapses spaces, and cuts
// to max characters. False when nothing is left or it looks like a key or token: such a value is
// dropped whole rather than stored in part.
func CleanText(raw string, max int) (string, bool) { panic("not ported: auth") }

// CleanVersion is a version string: letters, digits and . + - _, at most 64 of them.
func CleanVersion(raw string) (string, bool) { panic("not ported: auth") }

// ParseBridge splits the Myllra-Bridge header into the version and the adapters.
func ParseBridge(raw string) (version, adapter *string) { panic("not ported: auth") }

// CLIVersion is the version of the myllra command line or bridge: the bridge header, else the
// number in a myllra/<version> User-Agent.
func CLIVersion(userAgent, bridgeVersion *string) *string { panic("not ported: auth") }

// ClientSeen remembers what each session last said, so a session's row is written at most
// once a minute unless what it says changes.
type ClientSeen struct{ every time.Duration }

// NewClientSeen makes the record.
func NewClientSeen(every time.Duration) *ClientSeen { return &ClientSeen{every: every} }

// DueAt reports whether the session's row should be written now.
func (s *ClientSeen) DueAt(agentID int64, session string, info ClientInfo, now time.Time) bool {
	panic("not ported: auth")
}

// RecordClient writes what c's request said about its client to client_sessions, at most once
// a minute per session unless it changed. A failure only goes to the log.
func (s *Service) RecordClient(ctx context.Context, c *Caller, info ClientInfo) {
	panic("not ported: auth")
}

// ---- auth.rs, the SQL half ----

// CallerForKey finds the agent a myllra_sk_ key belongs to, by the key's SHA-256 through the
// unique index; nil key, an unknown, expired or revoked key, or a removed agent or person is
// 401. It stamps the agent seen and the key used at most once a minute.
func (s *Service) CallerForKey(ctx context.Context, key *string, session string) (*Caller, error) {
	panic("not ported: auth")
}

// CallerForOAuthAccess finds the agent a brokered myllra_oa_ access token belongs to; the
// scopes are the agent's that the token also names.
func (s *Service) CallerForOAuthAccess(ctx context.Context, token, session string) (*Caller, error) {
	panic("not ported: auth")
}

// CallerForAgent builds the Caller of a live agent the external OAuth validator picked, with
// scopes limited to those given.
func (s *Service) CallerForAgent(ctx context.Context, agentID int64, session string, scopes []string) (*Caller, error) {
	panic("not ported: auth")
}
