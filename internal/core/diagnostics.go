package core

// What a session says about its client (src/server/diagnostics.rs): the User-Agent, the MCP
// clientInfo, and for the local bridge its version and adapters. Kept in client_sessions for
// GET /api/v1/admin/sessions.
//
// All of it is client input, so every text is cleaned and cut here before it is stored, and one
// that holds a key or token is dropped whole. Nothing about the connection (address, port,
// headers other than these) is read. A write happens at most once a minute per session, or
// sooner when the client says something new.

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// The longest each text a client says about itself may be, in characters.
const (
	MaxUserAgentChars  = 200
	MaxClientNameChars = 100
	MaxVersionChars    = 64
	MaxAdapterChars    = 64
)

// ClientInfo is what one request says about its client. A field the request does not carry is
// nil. Every text is cleaned by CleanText.
type ClientInfo struct {
	UserAgent     *string
	MCPName       *string
	MCPVersion    *string
	BridgeVersion *string
	BridgeAdapter *string
}

// ClientInfoFromInitialize reads the MCP clientInfo of an initialize call's params:
// params.clientInfo.{name, version}. A clientInfo of the wrong shape says nothing and fails
// nothing.
func ClientInfoFromInitialize(params *jsonx.Value) ClientInfo {
	if params == nil {
		return ClientInfo{}
	}
	info := params.Get("clientInfo")
	var out ClientInfo
	if name, ok := info.Get("name").AsString(); ok {
		out.MCPName = cleaned(name, MaxClientNameChars)
	}
	if version, ok := info.Get("version").AsString(); ok {
		if v, ok := CleanVersion(version); ok {
			out.MCPVersion = &v
		}
	}
	return out
}

// Over is info's fields over what the session said before: a field info lacks keeps old's
// value, as the upsert in RecordClient does in the database.
func (info ClientInfo) Over(old ClientInfo) ClientInfo {
	pick := func(new, old *string) *string {
		if new != nil {
			return new
		}
		return old
	}
	return ClientInfo{
		UserAgent:     pick(info.UserAgent, old.UserAgent),
		MCPName:       pick(info.MCPName, old.MCPName),
		MCPVersion:    pick(info.MCPVersion, old.MCPVersion),
		BridgeVersion: pick(info.BridgeVersion, old.BridgeVersion),
		BridgeAdapter: pick(info.BridgeAdapter, old.BridgeAdapter),
	}
}

// same reports whether info and other say the same, field by field.
func (info ClientInfo) same(other ClientInfo) bool {
	eq := func(a, b *string) bool { return a == b || (a != nil && b != nil && *a == *b) }
	return eq(info.UserAgent, other.UserAgent) &&
		eq(info.MCPName, other.MCPName) &&
		eq(info.MCPVersion, other.MCPVersion) &&
		eq(info.BridgeVersion, other.BridgeVersion) &&
		eq(info.BridgeAdapter, other.BridgeAdapter)
}

// secretMarkers: every key, token and hook address the server hands out starts with one of
// these, under either name (myllra_sk_, myllra_oa_, myllra_in_, ...), or arrives as
// "Bearer <token>". They are matched without regard to ASCII case.
var secretMarkers = [...]string{"myllra_", "myller_", "bearer "}

// CleanText turns control characters and bidi overrides into spaces, collapses spaces, and cuts
// to maxChars characters. False when nothing is left or it looks like a key or token: such a
// value is dropped whole rather than stored in part.
//
// Characters are Unicode scalar values, as Rust's char: raw that is not UTF-8 is first read the
// way String::from_utf8_lossy reads it, so a header can be passed in as it came.
func CleanText(raw string, maxChars int) (string, bool) {
	spaced := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || isBidiControl(r) {
			return ' '
		}
		return r
	}, rustcompat.LossyString(raw))
	joined := strings.Join(strings.Fields(spaced), " ")
	if joined == "" {
		return "", false
	}
	lower := asciiLower(joined)
	for _, marker := range secretMarkers {
		if strings.Contains(lower, marker) {
			return "", false
		}
	}
	return firstChars(joined, maxChars), true
}

// isBidiControl reports the embeddings and overrides U+202A..U+202E and the isolates
// U+2066..U+2069, which can make text read differently from how it is stored.
func isBidiControl(r rune) bool {
	return (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069')
}

// cleaned is CleanText as an optional value: nil when nothing is to be kept.
func cleaned(raw string, maxChars int) *string {
	text, ok := CleanText(raw, maxChars)
	if !ok {
		return nil
	}
	return &text
}

// CleanVersion is a version string: letters, digits and . + - _, at most 64 of them.
func CleanVersion(raw string) (string, bool) {
	text, ok := CleanText(raw, MaxVersionChars+1)
	if !ok || utf8.RuneCountInString(text) > MaxVersionChars {
		return "", false
	}
	for _, r := range text {
		if !isASCIIAlnum(r) && r != '.' && r != '+' && r != '-' && r != '_' {
			return "", false
		}
	}
	return text, true
}

// ParseBridge splits the Myllra-Bridge header, "<version>; adapter=<name>[,<name>]", into the
// version and the adapters, each nil when missing or not well formed. Adapter names are lower
// case letters, digits, _ and -; others are left out.
func ParseBridge(raw string) (version, adapter *string) {
	parts := strings.Split(rustcompat.LossyString(raw), ";")
	if v, ok := CleanVersion(parts[0]); ok {
		version = &v
	}
	for _, part := range parts[1:] {
		list, ok := strings.CutPrefix(strings.TrimSpace(part), "adapter=")
		if !ok {
			continue
		}
		var names []string
		for _, name := range strings.Split(list, ",") {
			name = asciiLower(strings.TrimSpace(name))
			if name != "" && isAdapterName(name) {
				names = append(names, name)
			}
		}
		// Every name is ASCII, so bytes are characters here.
		joined := strings.Join(names, ",")
		if joined == "" {
			continue
		}
		if len(joined) > MaxAdapterChars {
			joined = joined[:MaxAdapterChars]
		}
		return version, &joined
	}
	return version, nil
}

func isAdapterName(name string) bool {
	for _, r := range name {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// CLIVersion is the version of the myllra command line or bridge behind a session: the bridge's
// own, else the number in a myllra/<version> (or myller/<version>, from before the rename)
// User-Agent.
func CLIVersion(userAgent, bridgeVersion *string) *string {
	if bridgeVersion != nil {
		v := *bridgeVersion
		return &v
	}
	if userAgent == nil {
		return nil
	}
	fields := strings.Fields(*userAgent)
	if len(fields) == 0 {
		return nil
	}
	name, version, ok := strings.Cut(fields[0], "/")
	if !ok {
		return nil
	}
	if lower := asciiLower(name); lower != "myllra" && lower != "myller" {
		return nil
	}
	if v, ok := CleanVersion(version); ok {
		return &v
	}
	return nil
}

// ClientSeen remembers what each session last said, so a session's row is written at most
// once a minute unless what it says changes, and likewise each MCP client name an agent's
// clients give (agent_clients, SPEC.md "Shared agents"). Per process, like the other "seen"
// throttles, and kept small the same way (limits.Keys): a session or name it has no room for is
// due, as if new. Safe for concurrent use; make one with NewClientSeen.
type ClientSeen struct {
	every time.Duration
	mu    sync.Mutex
	last  limits.Keys[clientSession, clientSaid]
	names limits.Keys[agentClient, agentClientSaid]
}

// agentClient is one MCP client name of an agent, as names are compared (ClientKey).
type agentClient struct {
	agentID int64
	client  string
}

// agentClientSaid is when a name was last written, and the Google sign-in app it came through.
type agentClientSaid struct {
	at  time.Time
	app string
}

type clientSession struct {
	agentID int64
	session string
}

type clientSaid struct {
	at   time.Time
	info ClientInfo
}

// NewClientSeen makes the record, with every as the longest a session goes unwritten.
func NewClientSeen(every time.Duration) *ClientSeen {
	stale := func(said clientSaid, now time.Time) bool { return since(now, said.at) >= every }
	staleName := func(said agentClientSaid, now time.Time) bool { return since(now, said.at) >= every }
	return &ClientSeen{
		every: every,
		last:  limits.NewKeys[clientSession](every, stale),
		names: limits.NewKeys[agentClient](every, staleName),
	}
}

// DueAt reports whether the session's row should be written now: never written by this
// process, written every or longer ago, or info adds something the row does not hold yet. It
// marks the row written when it says so.
func (s *ClientSeen) DueAt(agentID int64, session string, info ClientInfo, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := clientSession{agentID: agentID, session: session}
	old, ok := s.last.Get(key, now)
	if !ok {
		s.last.Put(key, clientSaid{at: now, info: info})
		return true
	}
	merged := info.Over(old.info)
	if since(now, old.at) < s.every && merged.same(old.info) {
		return false
	}
	s.last.Put(key, clientSaid{at: now, info: merged})
	return true
}

// NameDueAt reports whether an agent's row for the MCP client name compared as client should be
// written now: never written by this process, written every or longer ago, or the client came
// through another Google sign-in app (app, "" for none) than last time. It marks the row
// written when it says so.
func (s *ClientSeen) NameDueAt(agentID int64, client, app string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := agentClient{agentID: agentID, client: client}
	if old, ok := s.names.Get(key, now); ok && since(now, old.at) < s.every && old.app == app {
		return false
	}
	s.names.Put(key, agentClientSaid{at: now, app: app})
	return true
}

// since is now - at, and never less than zero (Instant::saturating_duration_since).
func since(now, at time.Time) time.Duration {
	return max(now.Sub(at), 0)
}

// recordClientSQL keeps what a session says; a field the request lacks keeps its old value.
const recordClientSQL = `insert into client_sessions
             (agent_id, session, key_id, user_agent, mcp_client_name, mcp_client_version,
              bridge_version, bridge_adapter)
         values ($1, $2, $3, $4, $5, $6, $7, $8)
         on conflict (agent_id, session) do update set
             key_id = coalesce(excluded.key_id, client_sessions.key_id),
             user_agent = coalesce(excluded.user_agent, client_sessions.user_agent),
             mcp_client_name = coalesce(excluded.mcp_client_name, client_sessions.mcp_client_name),
             mcp_client_version =
                 coalesce(excluded.mcp_client_version, client_sessions.mcp_client_version),
             bridge_version = coalesce(excluded.bridge_version, client_sessions.bridge_version),
             bridge_adapter = coalesce(excluded.bridge_adapter, client_sessions.bridge_adapter),
             last_seen_at = now()`

// RecordClient writes what c's request said about its client to client_sessions, at most once
// a minute per session unless it changed (Limits.ClientSeen; without one every call writes). An
// MCP client name also goes to agent_clients (recordAgentClient). A failure only goes to the
// log: it must not fail the request.
func (s *Service) RecordClient(ctx context.Context, c *Caller, info ClientInfo) {
	if info.MCPName != nil {
		s.recordAgentClient(ctx, c, *info.MCPName)
	}
	if s.Limits != nil && s.Limits.ClientSeen != nil &&
		!s.Limits.ClientSeen.DueAt(c.AgentID, c.Session, info, s.clock()) {
		return
	}
	var keyID *int64
	if c.KeyID > 0 {
		id := c.KeyID
		keyID = &id
	}
	_, err := s.DB.Pool.Exec(ctx, recordClientSQL, c.AgentID, c.Session, keyID, info.UserAgent,
		info.MCPName, info.MCPVersion, info.BridgeVersion, info.BridgeAdapter)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("could not record what the client says about itself", "error", err.Error())
	}
}

// clock is the time now: Now, else time.Now.
func (s *Service) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// recordAgentClientSQL keeps one MCP client name of an agent: the name as last given, and the
// Google sign-in app it last came through (null for none).
const recordAgentClientSQL = `insert into agent_clients (agent_id, client, name, oauth_client_id)
         values ($1, $2, $3, $4)
         on conflict (agent_id, client) do update set
             name = excluded.name,
             oauth_client_id = excluded.oauth_client_id,
             last_seen_at = now()`

// recordAgentClient writes the MCP client name c's initialize gave (cleaned already) to
// agent_clients, where each name an agent's clients give keeps a row of its own, however many
// clients share a session: at most once a minute per agent and name, or at once when it came
// through another app (Limits.ClientSeen; without one every call writes).
func (s *Service) recordAgentClient(ctx context.Context, c *Caller, name string) {
	client := ClientKey(name)
	if s.Limits != nil && s.Limits.ClientSeen != nil &&
		!s.Limits.ClientSeen.NameDueAt(c.AgentID, client, c.OAuthClientID, s.clock()) {
		return
	}
	var app *string
	if c.OAuthClientID != "" {
		id := c.OAuthClientID
		app = &id
	}
	_, err := s.DB.Pool.Exec(ctx, recordAgentClientSQL, c.AgentID, client, name, app)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("could not record which client uses an agent", "error", err.Error())
	}
}

// ---- text, as Rust reads it -----------------------------------------------------------------

// firstChars is the first n characters of s (s.chars().take(n)).
func firstChars(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// asciiLower lowers A-Z only, as Rust's to_ascii_lowercase.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}
