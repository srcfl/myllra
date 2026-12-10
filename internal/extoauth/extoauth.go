package extoauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jose"
	"github.com/srcfl/myllra/internal/jsonx"
)

// DefaultMaxTokenAge is MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS when unset.
const DefaultMaxTokenAge = 3600 * time.Second

// Config is the validator's settings. Secrets print as [hidden].
type Config struct {
	// Issuer is MYLLRA_OAUTH_ISSUER without a trailing slash; a token's iss must be it.
	Issuer string
	// JWKSURL and IntrospectionURL are found through OIDC discovery when nil.
	JWKSURL          *string
	IntrospectionURL *string
	// ClientID and ClientSecret authenticate introspection: HTTP Basic with both, client_id in
	// the form with only the id.
	ClientID     *string
	ClientSecret *string
	// Audience is the expected aud / RFC 8707 resource; <public url>/mcp when unset.
	Audience string
	// MaxTokenAge is the longest exp - iat a token may have, in whole seconds. The largest
	// Duration stands for no limit.
	MaxTokenAge    time.Duration
	PublicURL      string
	AllowedDomains []string
}

// String shows the settings with the client secret hidden.
func (c Config) String() string {
	opt := func(s *string) string {
		if s == nil {
			return "None"
		}
		return fmt.Sprintf("Some(%q)", *s)
	}
	secret := "None"
	if c.ClientSecret != nil {
		secret = `Some("[hidden]")`
	}
	return fmt.Sprintf("OAuthConfig { issuer: %q, jwks_url: %s, introspection_url: %s, client_id: %s, "+
		"client_secret: %s, audience: %q, max_token_age_secs: %d, public_url: %q, allowed_domains: %q }",
		c.Issuer, opt(c.JWKSURL), opt(c.IntrospectionURL), opt(c.ClientID), secret, c.Audience,
		int64(c.MaxTokenAge/time.Second), c.PublicURL, c.AllowedDomains)
}

// LogValue keeps the client secret out of the log.
func (c Config) LogValue() slog.Value { return slog.StringValue(c.String()) }

// ProtectedResourceMetadata is the RFC 9728 document at /.well-known/oauth-protected-resource.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// Validator checks external tokens. Safe for concurrent use.
type Validator struct {
	cfg Config
	svc *core.Service
	// maxAge is cfg.MaxTokenAge in seconds, math.MaxInt64 for no limit.
	maxAge int64
	http   *http.Client

	// mu guards the endpoints, as configured or as discovery found them, keys, which is made
	// once the key set's address is known, and the last discovery's outcome. Discovery fills
	// only what is still nil.
	mu               sync.Mutex
	jwksURL          *string
	introspectionURL *string
	keys             *jose.Cache
	// discovered is when the last discovery ended, zero before the first; discoverErr is what
	// it answered, nil when it read the issuer's metadata.
	discovered  time.Time
	discoverErr error
	// discovering is held by the one request that runs discovery; the others wait for it.
	discovering chan struct{}
}

// New makes a Validator. svc finds the person and agent a token stands for.
func New(cfg Config, svc *core.Service) (*Validator, error) {
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.Audience == "" {
		cfg.Audience = cfg.PublicURL + "/mcp"
	}
	maxAge := int64(cfg.MaxTokenAge / time.Second)
	if cfg.MaxTokenAge == math.MaxInt64 {
		// A Duration cannot hold every u64 of seconds the Rust build could; the largest one is
		// what a setting too large for it became.
		maxAge = math.MaxInt64
	}
	return &Validator{
		cfg:              cfg,
		svc:              svc,
		maxAge:           maxAge,
		http:             jose.NewClient(),
		jwksURL:          cfg.JWKSURL,
		introspectionURL: cfg.IntrospectionURL,
		discovering:      make(chan struct{}, 1),
	}, nil
}

// String names the validator without its secret.
func (v *Validator) String() string { return "OAuthValidator { cfg: " + v.cfg.String() + " }" }

// myllraScopes are the OAuth scopes the metadata offers.
var myllraScopes = []string{"myllra:read", "myllra:write", "myllra:hooks", "myllra:channels", "myllra:agents"}

// Metadata is the protected resource metadata.
func (v *Validator) Metadata() ProtectedResourceMetadata {
	return ProtectedResourceMetadata{
		Resource:               v.cfg.PublicURL + "/mcp",
		AuthorizationServers:   []string{v.cfg.Issuer},
		ScopesSupported:        slices.Clone(myllraScopes),
		BearerMethodsSupported: []string{"header"},
	}
}

// ResourceMetadataURL is the address of Metadata, for WWW-Authenticate.
func (v *Validator) ResourceMetadataURL() string {
	return v.cfg.PublicURL + "/.well-known/oauth-protected-resource"
}

// claims are what a checked token says about its bearer.
type claims struct {
	email string
	// scopes are the token's myllra scopes as Myllra's own; nil when it named none.
	scopes []string
	// agent is the token's myllra_agent claim.
	agent *string
}

// tokenTooLong is the 401 for a token longer than jose.MaxTokenBytes.
const tokenTooLong = "Bearer token is too long."

// Authenticate turns a token into the caller: the person's agent named by agentHeader, else
// their default, provisioned when new. A token longer than jose.MaxTokenBytes (16 KiB) is
// refused at once, before it is decoded or sent to the issuer. A token of three dot-separated
// parts is a JWT checked against the issuer's keys; any other is introspected (RFC 7662).
func (v *Validator) Authenticate(ctx context.Context, token string, agentHeader *string, session string) (*core.Caller, error) {
	if len(token) > jose.MaxTokenBytes {
		return nil, apierr.Unauthorized(tokenTooLong)
	}
	var (
		c   *claims
		err error
	)
	if strings.Count(token, ".") == 2 {
		c, err = v.verifyJWT(ctx, token)
	} else {
		c, err = v.introspect(ctx, token)
	}
	if err != nil {
		return nil, err
	}
	return v.svc.CallerForExternalOAuth(ctx, c.email, c.scopes, requestedAgent(agentHeader, c.agent), session)
}

// requestedAgent is the agent a request asks for: the Myllra-Agent header, trimmed, when it
// says anything; else the token's myllra_agent claim as it is.
func requestedAgent(header, claim *string) *string {
	if header != nil {
		if h := strings.TrimSpace(*header); h != "" {
			return &h
		}
	}
	return claim
}

// verifyJWT checks a JWT's signature against the issuer's key set (fetched once more when no
// key verifies it, at most once per jose.RefetchInterval) and then its claims.
func (v *Validator) verifyJWT(ctx context.Context, token string) (*claims, error) {
	keys, err := v.keySet(ctx)
	if err != nil {
		return nil, err
	}
	payload, err := keys.Verify(ctx, token)
	if err != nil {
		var invalid *jose.VerifyError
		if errors.As(err, &invalid) {
			return nil, apierr.Unauthorized(invalid.Reason)
		}
		return nil, v.jwksFailure(err)
	}
	return v.checkClaims(payload)
}

// keySet is the cache of the issuer's key set, at the address configured or discovered.
func (v *Validator) keySet(ctx context.Context) (*jose.Cache, error) {
	if keys := v.knownKeySet(); keys != nil {
		return keys, nil
	}
	if err := v.discover(ctx); err != nil {
		return nil, err
	}
	if keys := v.knownKeySet(); keys != nil {
		return keys, nil
	}
	return nil, apierr.Unavailable("OAuth issuer discovery provided no jwks_uri.")
}

// knownKeySet is the key set cache once its address is known (configured, or found by a
// discovery for either kind of token), else nil.
func (v *Validator) knownKeySet() *jose.Cache {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys == nil && v.jwksURL != nil {
		v.keys = &jose.Cache{URL: *v.jwksURL, Client: v.http}
	}
	return v.keys
}

func (v *Validator) jwksFailure(err error) error {
	switch jose.FetchFailureOf(err) {
	case jose.FetchUnreachable:
		v.log().Warn("failed to fetch OAuth JWKS", "error", err.Error())
		return apierr.Unavailable("Could not reach the OAuth JWKS endpoint.")
	case jose.FetchStatus:
		return apierr.Unavailable("OAuth JWKS endpoint returned an error.")
	case jose.FetchJSON:
		v.log().Warn("invalid OAuth JWKS JSON", "error", err.Error())
		return apierr.Unavailable("OAuth JWKS endpoint returned invalid JSON.")
	}
	return err
}

// checkClaims checks a verified JWT's claims, in the Rust build's order since each check has its
// own text: iss, aud, exp, nbf, the lifetime, email_verified, email and its domain. Then it reads
// the scopes (scope, else scp, see claimScopes) and myllra_agent.
func (v *Validator) checkClaims(payload jsonx.Value) (*claims, error) {
	obj, ok := payload.AsObject()
	if !ok {
		return nil, apierr.Unauthorized("Token payload must be a JSON object.")
	}
	iss, ok := obj["iss"].AsString()
	if !ok {
		return nil, apierr.Unauthorized("Token is missing iss claim.")
	}
	if strings.TrimRight(iss, "/") != v.cfg.Issuer {
		return nil, apierr.Unauthorized("Token issuer does not match.")
	}
	aud, ok := obj["aud"]
	if !ok {
		return nil, apierr.Unauthorized("Token is missing aud claim.")
	}
	if !v.audienceMatches(aud) {
		return nil, apierr.Unauthorized("Token audience does not match.")
	}
	now := v.now().Unix()
	skew := int64(jose.ClockSkew / time.Second)
	exp, ok := obj["exp"].AsI64()
	if !ok {
		return nil, apierr.Unauthorized("Token is missing exp claim.")
	}
	if now-skew >= exp {
		return nil, apierr.Unauthorized("Token has expired.")
	}
	if nbf, ok := obj["nbf"].AsI64(); ok && now+skew < nbf {
		return nil, apierr.Unauthorized("Token is not valid yet.")
	}
	if iat, ok := obj["iat"].AsI64(); ok && saturatingSub(exp, iat) > v.maxAge {
		return nil, apierr.Unauthorized("Token lifetime exceeds server maximum.")
	}
	if verified, present := obj["email_verified"]; present {
		if b, ok := verified.AsBool(); !ok || !b {
			return nil, apierr.Forbidden(notVerified)
		}
	} else if len(v.cfg.AllowedDomains) > 0 {
		return nil, apierr.Forbidden(notVerified)
	}
	email, _ := obj["email"].AsString()
	if strings.TrimSpace(email) == "" {
		return nil, apierr.Forbidden("Token is missing a verified email claim.")
	}
	if err := CheckEmailDomain(email, v.cfg.AllowedDomains); err != nil {
		return nil, err
	}

	scopes := claimScopes(obj["scope"])
	if scopes == nil {
		scopes = claimScopes(obj["scp"])
	}
	c := &claims{email: email, scopes: scopes}
	if agent, ok := obj["myllra_agent"].AsString(); ok {
		c.agent = &agent
	}
	return c, nil
}

const notVerified = "OAuth account e-mail is not verified."

// claimScopes reads a scope or scp claim: a space-separated string (RFC 9068 scope; Entra ID's
// scp) or an array of strings (scp at other issuers), through parseScopes. A claim that is
// missing or null is nil, as is one that names no myllra scope, so the agent's own scopes apply.
// Any other shape (a number, an object, an array holding a non-string) fails closed: an empty,
// non-nil list, so the token holds no scope at all rather than all of the agent's.
func claimScopes(value jsonx.Value) []string {
	if value.IsNull() {
		return nil
	}
	if s, ok := value.AsString(); ok {
		return parseScopes(s)
	}
	items, ok := value.AsArray()
	if !ok {
		return []string{}
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.AsString()
		if !ok {
			return []string{}
		}
		names = append(names, s)
	}
	return parseScopes(strings.Join(names, " "))
}

// audienceMatches takes an aud that is, or is an array holding, the configured audience or this
// server's /mcp address, trailing slashes aside.
func (v *Validator) audienceMatches(aud jsonx.Value) bool {
	want := strings.TrimRight(v.cfg.Audience, "/")
	mcpURL := strings.TrimRight(v.cfg.PublicURL, "/") + "/mcp"
	matches := func(s string) bool {
		s = strings.TrimRight(s, "/")
		return s == want || s == mcpURL
	}
	if s, ok := aud.AsString(); ok {
		return matches(s)
	}
	items, _ := aud.AsArray()
	for _, item := range items {
		if s, ok := item.AsString(); ok && matches(s) {
			return true
		}
	}
	return false
}

// saturatingSub is exp - iat, held at the ends of int64 as Rust's saturating_sub is.
func saturatingSub(a, b int64) int64 {
	switch {
	case b < 0 && a > math.MaxInt64+b:
		return math.MaxInt64
	case b > 0 && a < math.MinInt64+b:
		return math.MinInt64
	}
	return a - b
}

// parseScopes maps the myllra scopes of an OAuth scope string (and the old myller ones) to
// Myllra's own, each once, in the order first named. A string with none (standard OIDC "openid
// email profile") is nil, so the agent's own scopes apply.
func parseScopes(raw string) []string {
	var mapped []string
	for _, item := range strings.Fields(raw) {
		name, ok := strings.CutPrefix(item, "myllra:")
		if !ok {
			name, ok = strings.CutPrefix(item, "myller:")
		}
		if !ok || !slices.Contains(myllraScopes, "myllra:"+name) {
			continue
		}
		if mapped == nil {
			mapped = []string{}
		}
		if !slices.Contains(mapped, name) {
			mapped = append(mapped, name)
		}
	}
	return mapped
}

// SupportedScopes are the scopes a token may carry.
func SupportedScopes() []string { return slices.Clone(core.DefaultScopes) }

// EmailDomain is the part of an address after its @, as written: nil when the address,
// trimmed, has no @, nothing before or after it, or a second @.
func EmailDomain(email string) (string, bool) {
	local, domain, ok := strings.Cut(strings.TrimSpace(email), "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return "", false
	}
	return domain, true
}

// CheckEmailDomain refuses an address outside allowed (when allowed is not empty), comparing
// domains without regard to ASCII case.
func CheckEmailDomain(email string, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	domain, ok := EmailDomain(email)
	if !ok {
		return apierr.Forbidden("OAuth account e-mail address is malformed.")
	}
	for _, a := range allowed {
		if equalFoldASCII(a, domain) {
			return nil
		}
	}
	return apierr.Forbidden("OAuth account e-mail domain is not permitted on this server.")
}

// equalFoldASCII is Rust's eq_ignore_ascii_case: only A-Z fold, so the Kelvin sign is not a k.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

func (v *Validator) now() time.Time {
	if v.svc != nil && v.svc.Now != nil {
		return v.svc.Now()
	}
	return time.Now()
}

func (v *Validator) log() *slog.Logger {
	if v.svc != nil && v.svc.Log != nil {
		return v.svc.Log
	}
	return slog.Default()
}
