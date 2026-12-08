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
)

// The longest each text a client says about itself may be, in characters.
const (
	MaxUserAgentChars  = 200
	MaxClientNameChars = 100
	MaxVersionChars    = 64
	MaxAdapterChars    = 64
)

// clientSeenPruneAbove is how many sessions ClientSeen holds before it drops the ones that are
// due anyway.
const clientSeenPruneAbove = 10_000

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
	}, lossyUTF8(raw))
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
	parts := strings.Split(lossyUTF8(raw), ";")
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
// once a minute unless what it says changes. Per process, like the other "seen" throttles.
// Safe for concurrent use.
type ClientSeen struct {
	every time.Duration
	mu    sync.Mutex
	last  map[clientSession]clientSaid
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
	return &ClientSeen{every: every, last: map[clientSession]clientSaid{}}
}

// DueAt reports whether the session's row should be written now: never written by this
// process, written every or longer ago, or info adds something the row does not hold yet. It
// marks the row written when it says so.
func (s *ClientSeen) DueAt(agentID int64, session string, info ClientInfo, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[clientSession]clientSaid{}
	}
	if len(s.last) > clientSeenPruneAbove {
		for key, said := range s.last {
			if since(now, said.at) >= s.every {
				delete(s.last, key)
			}
		}
	}
	key := clientSession{agentID: agentID, session: session}
	old, ok := s.last[key]
	if !ok {
		s.last[key] = clientSaid{at: now, info: info}
		return true
	}
	merged := info.Over(old.info)
	if since(now, old.at) < s.every && merged.same(old.info) {
		return false
	}
	s.last[key] = clientSaid{at: now, info: merged}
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
// a minute per session unless it changed (Limits.ClientSeen; without one every call writes). A
// failure only goes to the log: it must not fail the request.
func (s *Service) RecordClient(ctx context.Context, c *Caller, info ClientInfo) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if s.Limits != nil && s.Limits.ClientSeen != nil &&
		!s.Limits.ClientSeen.DueAt(c.AgentID, c.Session, info, now()) {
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

// lossyUTF8 is String::from_utf8_lossy: each maximal ill-formed subsequence becomes one U+FFFD,
// as Unicode recommends and Rust does. Go's own conversions differ: a range loop gives one
// U+FFFD per bad byte, strings.ToValidUTF8 one per run of bad bytes.
func lossyUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r != utf8.RuneError || size > 1 {
			b.WriteString(s[i : i+size])
			i += size
			continue
		}
		b.WriteRune(utf8.RuneError)
		i += illFormedLen(s[i:])
	}
	return b.String()
}

// illFormedLen is the length of the maximal ill-formed subsequence s starts with: the lead byte
// and every continuation byte that could still have made a character with it.
func illFormedLen(s string) int {
	lead := s[0]
	need, lo, hi := 0, byte(0x80), byte(0xBF)
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 1
	case lead == 0xE0:
		need, lo = 2, 0xA0
	case lead >= 0xE1 && lead <= 0xEC, lead == 0xEE, lead == 0xEF:
		need = 2
	case lead == 0xED:
		need, hi = 2, 0x9F
	case lead == 0xF0:
		need, lo = 3, 0x90
	case lead >= 0xF1 && lead <= 0xF3:
		need = 3
	case lead == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	n := 1
	for k := range need {
		if n >= len(s) {
			return n
		}
		c := s[n]
		if k == 0 && (c < lo || c > hi) || k > 0 && (c < 0x80 || c > 0xBF) {
			return n
		}
		n++
	}
	return n
}
