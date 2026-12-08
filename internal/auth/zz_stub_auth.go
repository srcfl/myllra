package auth

import (
	"context"
	"net/http"
	"net/netip"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/limits"
)

// OAuthAccessPrefix starts a token from the built-in Google broker.
const OAuthAccessPrefix = "myllra_oa_"

// Config is what authentication needs besides the Service.
type Config struct {
	// AdminToken switches the admin API on; empty leaves it off (503).
	AdminToken string
	// TrustProxy honours X-Forwarded-For for the failure limit (MYLLRA_TRUST_PROXY).
	TrustProxy bool
	// AuthFailLimit is the failed attempts per IP per minute (MYLLRA_AUTH_FAIL_LIMIT).
	AuthFailLimit int
	// OAuth validates external OAuth 2.1 tokens; nil when MYLLRA_OAUTH_ISSUER is unset.
	OAuth *extoauth.Validator
}

// Authenticator checks callers.
type Authenticator struct {
	svc      *core.Service
	cfg      Config
	failures *limits.RateLimiter[netip.Addr]
}

// New makes an Authenticator.
func New(svc *core.Service, cfg Config) *Authenticator { panic("not ported: auth") }

// Caller authenticates a REST request: the token from Authorization, the session from
// Myllra-Session, Myllra-Agent checked, the client recorded. A 401 counts against the client IP,
// and past the limit the answer is 429 instead.
func (a *Authenticator) Caller(r *http.Request) (*core.Caller, error) { panic("not ported: auth") }

// CallerWithSession authenticates with a session the transport worked out itself (MCP), with
// no failure limit: the transport applies it.
func (a *Authenticator) CallerWithSession(ctx context.Context, h http.Header, session string) (*core.Caller, error) {
	panic("not ported: auth")
}

// Admin checks the admin token: 503 when the server has none, 401 when it is missing or wrong
// (compared as SHA-512 in constant time), with the failure limit.
func (a *Authenticator) Admin(r *http.Request) (core.Admin, error) { panic("not ported: auth") }

// RecordFailure counts a failed attempt from ip; past the limit it returns 429 rate_limited.
func (a *Authenticator) RecordFailure(ip netip.Addr) *apierr.Error { panic("not ported: auth") }

// ClientIP is the request's client address for the failure limit.
func (a *Authenticator) ClientIP(r *http.Request) netip.Addr { panic("not ported: auth") }

// ClientIP reads X-Forwarded-For's first address only when trustProxy, else peer, else
// 127.0.0.1.
func ClientIP(h http.Header, peer netip.Addr, trustProxy bool) netip.Addr {
	panic("not ported: auth")
}

// Bearer is the token after "Bearer " in Authorization (any case), if there is one.
func Bearer(h http.Header) (string, bool) { panic("not ported: auth") }

// SessionFromHeaders reads Myllra-Session, else Myller-Session, checked by rules.Session; one
// that is not UTF-8 is 400.
func SessionFromHeaders(h http.Header) (string, error) { panic("not ported: auth") }

// ClientFromHeaders is the client of a request from its User-Agent alone, for the audit log.
func ClientFromHeaders(h http.Header) *string { panic("not ported: auth") }

// ClientInfoFromHeaders reads User-Agent and Myllra-Bridge.
func ClientInfoFromHeaders(h http.Header) core.ClientInfo { panic("not ported: auth") }
