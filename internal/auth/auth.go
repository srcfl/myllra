package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/tokens"
)

// OAuthAccessPrefix starts a token from the built-in Google broker.
const OAuthAccessPrefix = "myllra_oa_"

// The answers of the checks, as the Rust build words them.
const (
	adminOffText        = "The admin API is off on this server; start it with MYLLRA_ADMIN_TOKEN set."
	noAdminTokenText    = "Send the admin token as \"Authorization: Bearer <token>\"."
	wrongAdminTokenText = "The admin token is wrong; use the one the server was started with."
	sessionNotUTF8Text  = "The Myllra-Session header must be UTF-8 text."
	otherAgentText      = "This key belongs to %s, not to the agent the request names in Myllra-Agent (--agent on the command line)."
)

// Config is what authentication needs besides the Service. Its String and LogValue hide the
// admin token.
type Config struct {
	// AdminToken switches the admin API on; empty leaves it off (503).
	AdminToken string
	// TrustProxy honours X-Forwarded-For for the failure limit (MYLLRA_TRUST_PROXY).
	TrustProxy bool
	// AuthFailLimit is the failed attempts per address per minute (MYLLRA_AUTH_FAIL_LIMIT); an
	// IPv6 address counts with the rest of its /64 (failureKey).
	AuthFailLimit int
	// OAuth validates external OAuth 2.1 tokens; nil when MYLLRA_OAUTH_ISSUER is unset.
	OAuth *extoauth.Validator
}

// String never shows the admin token.
func (c Config) String() string {
	return fmt.Sprintf("auth.Config{AdminToken:%s TrustProxy:%t AuthFailLimit:%d OAuth:%t}",
		hidden(c.AdminToken), c.TrustProxy, c.AuthFailLimit, c.OAuth != nil)
}

// LogValue never shows the admin token.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("admin_token", hidden(c.AdminToken)),
		slog.Bool("trust_proxy", c.TrustProxy),
		slog.Int("auth_fail_limit", c.AuthFailLimit),
		slog.Bool("oauth", c.OAuth != nil),
	)
}

func hidden(secret string) string {
	if secret == "" {
		return "none"
	}
	return "[hidden]"
}

// failureCounter counts failed attempts per client address: Hit is ok while the address is
// within its limit, and otherwise says how many whole seconds until one more would pass.
type failureCounter interface {
	Hit(ip netip.Addr) (retryAfter uint64, ok bool)
}

// Authenticator checks callers, for REST, MCP and the portal alike, so the order of the checks
// and the failure limit are the same everywhere. Safe for concurrent use.
//
// It holds the SHA-512 of the admin token, never the token itself.
type Authenticator struct {
	svc      *core.Service
	cfg      Config
	failures failureCounter
	// adminHash is the SHA-512 of the admin token; nil when the admin API is off.
	adminHash *[64]byte
}

// New makes an Authenticator.
func New(svc *core.Service, cfg Config) *Authenticator {
	return newAuthenticator(svc, cfg, limits.PerMinute[netip.Addr](cfg.AuthFailLimit))
}

func newAuthenticator(svc *core.Service, cfg Config, failures failureCounter) *Authenticator {
	a := &Authenticator{svc: svc, failures: failures}
	if cfg.AdminToken != "" {
		// Comparing SHA-512 hashes keeps the time the same whatever the lengths are (CNSA 2.0).
		sum := tokens.Hash512(cfg.AdminToken)
		a.adminHash = &sum
		cfg.AdminToken = ""
	}
	a.cfg = cfg
	return a
}

// Caller authenticates a REST request: the token from Authorization, the session from
// Myllra-Session, Myllra-Agent checked, the client recorded. A 401 counts against the client IP,
// and past the limit the answer is 429 instead.
func (a *Authenticator) Caller(r *http.Request) (*core.Caller, error) {
	c, err := a.caller(r.Context(), r.Header)
	if c != nil {
		c.Host = a.Host(r)
	}
	return c, a.counted(r, err)
}

// Host is the address a request reached the server at: X-Forwarded-Host when the server trusts
// its proxy (MYLLRA_TRUST_PROXY) and the proxy sent one, else the Host header.
func (a *Authenticator) Host(r *http.Request) string {
	if a.cfg.TrustProxy {
		if forwarded, ok := first(r.Header, "X-Forwarded-Host"); ok {
			host, _, _ := strings.Cut(forwarded, ",")
			if host = strings.TrimSpace(host); host != "" {
				return host
			}
		}
	}
	return r.Host
}

func (a *Authenticator) caller(ctx context.Context, h http.Header) (*core.Caller, error) {
	session, err := SessionFromHeaders(h)
	if err != nil {
		return nil, err
	}
	return a.CallerWithSession(ctx, h, session)
}

// CallerWithSession authenticates with a session the transport worked out itself (MCP), with
// no failure limit: the transport applies it (RecordFailure), since it answers a 401 its own way.
// A caller that passes leaves what its headers say about its client (core.Service.RecordClient).
func (a *Authenticator) CallerWithSession(ctx context.Context, h http.Header, session string) (*core.Caller, error) {
	c, err := a.identify(ctx, h, session)
	if err != nil {
		return nil, err
	}
	c.Client = ClientInfoFromHeaders(h)
	a.svc.RecordClient(ctx, c, c.Client)
	return c, nil
}

// identify finds the caller of a static myllra_sk_ agent key, a brokered myllra_oa_ OAuth access
// token, or (if configured) an external OAuth 2.1 bearer token, in that order of checks.
func (a *Authenticator) identify(ctx context.Context, h http.Header, session string) (*core.Caller, error) {
	token, hasToken := Bearer(h)
	named := agentNamed(h)
	if hasToken {
		if api.HasPrefix(token, OAuthAccessPrefix) {
			c, err := a.svc.CallerForOAuthAccess(ctx, token, session)
			if err != nil {
				return nil, err
			}
			return a.checkAgentNamed(ctx, c, named)
		}
		if a.cfg.OAuth != nil && !api.HasPrefix(token, api.AgentKeyPrefix) {
			// An external token belongs to a person, so here the header picks the agent.
			return a.cfg.OAuth.Authenticate(ctx, token, named, session)
		}
	}
	var key *string
	if hasToken {
		key = &token
	}
	c, err := a.svc.CallerForKey(ctx, key, session)
	if err != nil {
		return nil, err
	}
	return a.checkAgentNamed(ctx, c, named)
}

// checkAgentNamed is theAgentNamed, where a handle the caller's agent gave up in a rename also
// names it for as long as that alias lives (core.IsAliasOf): a tool that still sends the old
// handle goes on working for 30 days.
func (a *Authenticator) checkAgentNamed(ctx context.Context, c *core.Caller, named *string) (*core.Caller, error) {
	checked, err := theAgentNamed(c, named)
	if err == nil {
		return checked, nil
	}
	alias, aliasErr := a.svc.IsAliasOf(ctx, strings.ToLower(strings.TrimSpace(*named)), c.AgentID)
	if aliasErr != nil {
		return nil, aliasErr
	}
	if alias {
		return c, nil
	}
	return nil, err
}

// agentNamed is Myllra-Agent (else Myller-Agent) when the request carries it as UTF-8 text.
func agentNamed(h http.Header) *string {
	name, ok := firstOf(h, api.AgentHeader, api.LegacyAgentHeader)
	if !ok || !utf8.ValidString(name) {
		return nil
	}
	return &name
}

// theAgentNamed checks the agent a caller says in Myllra-Agent it means to be. A key that
// belongs to another agent is then refused with 403 forbidden, before anything is done in that
// agent's name. Two tools on one machine can pick up each other's key; this is what stops the
// wrong one at its first call. Handles are matched without regard to ASCII case. A header that
// is missing or empty asks for nothing.
//
// The answer names the key's own agent. The caller holds that key, so GET /api/v1/me would
// tell it the same.
func theAgentNamed(c *core.Caller, named *string) (*core.Caller, error) {
	if named == nil {
		return c, nil
	}
	name := strings.TrimSpace(*named)
	if name == "" || asciiEqualFold(name, c.Handle) {
		return c, nil
	}
	return nil, apierr.Forbidden(fmt.Sprintf(otherAgentText, c.Handle))
}

// Admin checks the admin token: 503 when the server has none, 401 when it is missing or wrong
// (compared as SHA-512 in constant time), with the failure limit.
func (a *Authenticator) Admin(r *http.Request) (core.Admin, error) {
	admin, err := a.admin(r.Header)
	return admin, a.counted(r, err)
}

func (a *Authenticator) admin(h http.Header) (core.Admin, error) {
	if a.adminHash == nil {
		return core.Admin{}, apierr.Unavailable(adminOffText)
	}
	given, ok := Bearer(h)
	if !ok {
		return core.Admin{}, apierr.Unauthorized(noAdminTokenText)
	}
	sum := tokens.Hash512(given)
	if subtle.ConstantTimeCompare(sum[:], a.adminHash[:]) != 1 {
		return core.Admin{}, apierr.Unauthorized(wrongAdminTokenText)
	}
	return core.NewAdmin(ClientFromHeaders(h)), nil
}

// counted applies the failure limit to the outcome of a check: a 401 counts against the
// client's address, and past the limit it is answered 429 instead. Any other outcome passes.
func (a *Authenticator) counted(r *http.Request, err error) error {
	var refused *apierr.Error
	if !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized {
		return err
	}
	if limited := a.RecordFailure(a.ClientIP(r)); limited != nil {
		return limited
	}
	return err
}

// RecordFailure counts a failed attempt from ip (a bad key, a bad admin token, an unknown hook
// token) against failureKey(ip); past the limit it returns 429 rate_limited.
//
// The limiter holds at most limits.TrackAtMost (100,000) addresses. While it is full of
// addresses that failed within the last minute, a failure from one it does not hold passes
// uncounted, with its usual answer, rather than being refused. That is what fails safe for
// honest clients: refusing would let whoever fills the limiter (from many addresses, or behind a
// trusted proxy with made-up X-Forwarded-For entries) turn every other new client's 401 into a
// 429, and a 401 is how an MCP client finds the OAuth sign-in and how the command line learns
// its key is wrong. It would guard nothing either: the limit is asked only once a check has
// failed, so a valid key passes from a limited address too, and a right guess is answered 200
// whatever the limit says.
func (a *Authenticator) RecordFailure(ip netip.Addr) *apierr.Error {
	retryAfter, ok := a.failures.Hit(failureKey(ip))
	if ok {
		return nil
	}
	if m := a.svc.Metrics; m != nil {
		m.AuthRateLimited.Add(1)
	}
	return apierr.RateLimited(retryAfter)
}

// translatedIPv4 are the NAT64 prefixes whose addresses carry an IPv4 client in their low bits
// (RFC 6052's 64:ff9b::/96 and RFC 8215's 64:ff9b:1::/48): a translator in front of the server
// shows every IPv4 client inside one /64 there.
var translatedIPv4 = [...]netip.Prefix{
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// failureKey is what failures from ip count against. An IPv6 address counts with the rest of its
// /64, the block one host or one network is given, so that a host cannot fail from fresh
// addresses of its own without end. An IPv4 address counts alone, and so does one written as
// IPv6: ::ffff:192.0.2.7 counts as 192.0.2.7, and a NAT64 address as itself.
func failureKey(ip netip.Addr) netip.Addr {
	ip = ip.Unmap().WithZone("")
	if !ip.Is6() {
		return ip
	}
	for _, nat64 := range translatedIPv4 {
		if nat64.Contains(ip) {
			return ip
		}
	}
	block, _ := ip.Prefix(64)
	return block.Addr()
}

// ClientIP is the request's client address for the failure limit.
func (a *Authenticator) ClientIP(r *http.Request) netip.Addr {
	return ClientIP(r.Header, peerAddr(r), a.cfg.TrustProxy)
}

// peerAddr is the address the connection comes from, or the zero Addr when RemoteAddr holds
// none (a request a test made by hand).
func peerAddr(r *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	// Rust's IpAddr keeps no zone; the zone is the socket's, not the address's.
	return peer.Addr().WithZone("")
}

// ClientIP reads X-Forwarded-For's first address only when trustProxy, else peer, else
// 127.0.0.1 (a request with no peer, as in tests).
func ClientIP(h http.Header, peer netip.Addr, trustProxy bool) netip.Addr {
	if trustProxy {
		if xff, ok := first(h, "X-Forwarded-For"); ok && visibleASCII(xff) {
			head, _, _ := strings.Cut(xff, ",")
			// Rust's IpAddr takes no zone.
			if ip, err := netip.ParseAddr(strings.TrimSpace(head)); err == nil && ip.Zone() == "" {
				return ip
			}
		}
	}
	if peer.IsValid() {
		return peer
	}
	return netip.AddrFrom4([4]byte{127, 0, 0, 1})
}

// Bearer is the token after "Bearer " in Authorization (any case), if there is one.
func Bearer(h http.Header) (string, bool) {
	value, ok := first(h, "Authorization")
	if !ok || !visibleASCII(value) {
		return "", false
	}
	scheme, token, ok := strings.Cut(value, " ")
	token = strings.TrimSpace(token)
	if !ok || !asciiEqualFold(scheme, "bearer") || token == "" {
		return "", false
	}
	return token, true
}

// SessionFromHeaders reads Myllra-Session, else Myller-Session, checked by rules.Session; one
// that is not UTF-8 is 400 like any bad label. A request with neither is in the default session.
func SessionFromHeaders(h http.Header) (string, error) {
	label, ok := firstOf(h, api.SessionHeader, api.LegacySessionHeader)
	if !ok {
		return rules.Session(nil)
	}
	if !utf8.ValidString(label) {
		return "", apierr.Invalid(sessionNotUTF8Text)
	}
	return rules.Session(&label)
}

// ClientFromHeaders is the client of a request from its User-Agent alone, for the audit log:
// myllra/<version> for the command line, else the User-Agent as it is. Nil without one. Nothing
// else about the connection is read.
func ClientFromHeaders(h http.Header) *string {
	return core.DescribeClient(userAgent(h), nil, nil, nil)
}

// ClientInfoFromHeaders reads User-Agent and Myllra-Bridge.
func ClientInfoFromHeaders(h http.Header) core.ClientInfo {
	info := core.ClientInfo{UserAgent: userAgent(h)}
	if bridge, ok := first(h, api.BridgeHeader); ok {
		info.BridgeVersion, info.BridgeAdapter = core.ParseBridge(bridge)
	}
	return info
}

// userAgent is the request's User-Agent, cleaned; nil without one.
func userAgent(h http.Header) *string {
	raw, ok := first(h, "User-Agent")
	if !ok {
		return nil
	}
	ua, ok := core.CleanText(raw, core.MaxUserAgentChars)
	if !ok {
		return nil
	}
	return &ua
}

// ---- headers, as axum reads them --------------------------------------------------------------

// first is the first value of the header name, and whether the request carries it at all
// (HeaderMap::get). A header sent empty is there; Header.Get could not tell it from a missing one.
func first(h http.Header, name string) (string, bool) {
	if values := h.Values(name); len(values) > 0 {
		return values[0], true
	}
	return "", false
}

// firstOf is the first of names the request carries, so a current header that is there wins
// over its legacy name even when it is empty.
func firstOf(h http.Header, names ...string) (string, bool) {
	for _, name := range names {
		if value, ok := first(h, name); ok {
			return value, true
		}
	}
	return "", false
}

// visibleASCII is what HeaderValue::to_str takes: visible ASCII and tabs only.
func visibleASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b != '\t' && (b < 0x20 || b >= 0x7f) {
			return false
		}
	}
	return true
}

// asciiEqualFold is Rust's eq_ignore_ascii_case: equal once A-Z are lowered, byte for byte.
// strings.EqualFold also folds non-ASCII letters (the Kelvin sign is a k there), which Rust
// does not.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
