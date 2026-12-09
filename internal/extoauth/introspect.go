package extoauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jose"
	"github.com/srcfl/myllra/internal/jsonx"
)

// ---- OIDC discovery ----

// DiscoveryTTL is how long what OIDC discovery found stands, what it lacked included, before an
// endpoint that is still missing sends discovery to the issuer again. DiscoveryRetry is how long
// a discovery that failed stands. Either way a token, bogus or not, costs the issuer at most one
// discovery request in that time, not one each.
const (
	DiscoveryTTL   = 5 * time.Minute
	DiscoveryRetry = 30 * time.Second
)

// discover reads the issuer's /.well-known/openid-configuration and keeps its jwks_uri and
// introspection_endpoint where the configuration named none. It runs when one of them is wanted
// and still missing, at most once per DiscoveryTTL (DiscoveryRetry after one that failed):
// until then it answers as the last one did. Requests that want it at once share one run.
func (v *Validator) discover(ctx context.Context) error {
	select {
	case v.discovering <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-v.discovering }()

	v.mu.Lock()
	if !v.discovered.IsZero() {
		stands := DiscoveryTTL
		if v.discoverErr != nil {
			stands = DiscoveryRetry
		}
		if age := v.now().Sub(v.discovered); age >= 0 && age < stands {
			err := v.discoverErr
			v.mu.Unlock()
			return err
		}
	}
	v.mu.Unlock()

	err := v.fetchDiscovery(ctx)
	if ctx.Err() != nil {
		// A request that went away says nothing about the issuer.
		return err
	}
	v.mu.Lock()
	v.discovered, v.discoverErr = v.now(), err
	v.mu.Unlock()
	return err
}

// fetchDiscovery asks the issuer for its metadata and keeps the endpoints still missing.
func (v *Validator) fetchDiscovery(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.Issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		v.log().Warn("failed OIDC discovery", "error", err.Error())
		return apierr.Unavailable("Could not reach the OAuth issuer metadata endpoint.")
	}
	body, err := jose.Fetch(v.http, req)
	switch jose.FetchFailureOf(err) {
	case jose.FetchOK:
		if err != nil {
			return err
		}
	case jose.FetchUnreachable:
		v.log().Warn("failed OIDC discovery", "error", err.Error())
		return apierr.Unavailable("Could not reach the OAuth issuer metadata endpoint.")
	case jose.FetchStatus:
		return apierr.Unavailable("OAuth issuer metadata endpoint returned an error.")
	case jose.FetchJSON:
		v.log().Warn("invalid OIDC discovery JSON", "error", err.Error())
		return apierr.Unavailable("OAuth issuer metadata is invalid JSON.")
	}
	doc, err := parseDiscovery(body)
	if err != nil {
		v.log().Warn("invalid OIDC discovery JSON", "error", err.Error())
		return apierr.Unavailable("OAuth issuer metadata is invalid JSON.")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.jwksURL == nil {
		v.jwksURL = doc.jwksURI
	}
	if v.introspectionURL == nil {
		v.introspectionURL = doc.introspectionEndpoint
	}
	return nil
}

type discovery struct {
	jwksURI               *string
	introspectionEndpoint *string
}

func parseDiscovery(body []byte) (discovery, error) {
	obj, err := object(body)
	if err != nil {
		return discovery{}, err
	}
	var d discovery
	if d.jwksURI, err = optString(obj, "jwks_uri"); err != nil {
		return discovery{}, err
	}
	if d.introspectionEndpoint, err = optString(obj, "introspection_endpoint"); err != nil {
		return discovery{}, err
	}
	return d, nil
}

// ---- RFC 7662 introspection ----

// introspect asks the issuer's introspection endpoint about an opaque token and checks the
// answer as checkClaims checks a JWT, with the texts the Rust build gave this path. The token
// goes only into the form body.
func (v *Validator) introspect(ctx context.Context, token string) (*claims, error) {
	endpoint, err := v.introspectionEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	form := "token=" + formEncode(token)
	if v.cfg.ClientID != nil && v.cfg.ClientSecret == nil {
		form += "&client_id=" + formEncode(*v.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form))
	if err != nil {
		v.log().Warn("OAuth introspection failed", "error", err.Error())
		return nil, apierr.Unavailable("Could not reach the OAuth introspection endpoint.")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if v.cfg.ClientID != nil && v.cfg.ClientSecret != nil {
		req.SetBasicAuth(*v.cfg.ClientID, *v.cfg.ClientSecret)
	}
	body, err := jose.Fetch(v.http, req)
	switch jose.FetchFailureOf(err) {
	case jose.FetchOK:
		if err != nil {
			return nil, err
		}
	case jose.FetchUnreachable:
		v.log().Warn("OAuth introspection failed", "error", err.Error())
		return nil, apierr.Unavailable("Could not reach the OAuth introspection endpoint.")
	case jose.FetchStatus:
		return nil, apierr.Unauthorized("OAuth token introspection failed.")
	case jose.FetchJSON:
		return nil, apierr.Unauthorized("OAuth introspection returned invalid JSON.")
	}
	info, err := parseIntrospection(body)
	if err != nil {
		return nil, apierr.Unauthorized("OAuth introspection returned invalid JSON.")
	}
	return v.checkIntrospection(info)
}

// introspectionEndpoint is the endpoint configured or discovered. Discovery that fails here only
// means there is none.
func (v *Validator) introspectionEndpoint(ctx context.Context) (string, error) {
	v.mu.Lock()
	endpoint := v.introspectionURL
	v.mu.Unlock()
	if endpoint == nil {
		if err := v.discover(ctx); err != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		v.mu.Lock()
		endpoint = v.introspectionURL
		v.mu.Unlock()
	}
	if endpoint == nil {
		return "", apierr.Unauthorized("Opaque OAuth tokens are not configured on this server.")
	}
	return *endpoint, nil
}

// introspection is an RFC 7662 answer, read as serde read the Rust IntrospectionResponse.
type introspection struct {
	active        bool
	iss           *string
	aud           *jsonx.Value
	exp           *int64
	iat           *int64
	nbf           *int64
	scope         *string
	email         *string
	emailVerified *bool
	username      *string
	myllraAgent   *string
}

// parseIntrospection reads an answer: active must be a bool; every other member may be missing
// or null, and must otherwise have its type (exp, iat and nbf an integer that fits i64). Unknown
// members are skipped.
func parseIntrospection(body []byte) (*introspection, error) {
	obj, err := object(body)
	if err != nil {
		return nil, err
	}
	active, ok := obj["active"].AsBool()
	if !ok {
		return nil, errors.New("active must be a bool")
	}
	info := &introspection{active: active}
	for name, field := range map[string]**string{
		"iss": &info.iss, "scope": &info.scope, "email": &info.email,
		"username": &info.username, "myllra_agent": &info.myllraAgent,
	} {
		if *field, err = optString(obj, name); err != nil {
			return nil, err
		}
	}
	for name, field := range map[string]**int64{"exp": &info.exp, "iat": &info.iat, "nbf": &info.nbf} {
		if *field, err = optI64(obj, name); err != nil {
			return nil, err
		}
	}
	if aud, present := obj["aud"]; present && !aud.IsNull() {
		info.aud = &aud
	}
	if ev, present := obj["email_verified"]; present && !ev.IsNull() {
		b, ok := ev.AsBool()
		if !ok {
			return nil, errors.New("email_verified must be a bool")
		}
		info.emailVerified = &b
	}
	return info, nil
}

// checkIntrospection checks an answer in the Rust build's order: active, iss, aud, exp and the
// lifetime (only with an exp), nbf, email_verified, the address (email, else username) and its
// domain.
func (v *Validator) checkIntrospection(info *introspection) (*claims, error) {
	if !info.active {
		return nil, apierr.Unauthorized("OAuth token is inactive or revoked.")
	}
	if info.iss != nil && strings.TrimRight(*info.iss, "/") != v.cfg.Issuer {
		return nil, apierr.Unauthorized("OAuth token issuer does not match.")
	}
	if info.aud != nil && !v.audienceMatches(*info.aud) {
		return nil, apierr.Unauthorized("OAuth token audience does not match.")
	}
	now := v.now().Unix()
	skew := int64(jose.ClockSkew / time.Second)
	if info.exp != nil {
		if now-skew >= *info.exp {
			return nil, apierr.Unauthorized("OAuth token has expired.")
		}
		if info.iat != nil && saturatingSub(*info.exp, *info.iat) > v.maxAge {
			return nil, apierr.Unauthorized("OAuth token lifetime exceeds server limit.")
		}
	}
	if info.nbf != nil && now+skew < *info.nbf {
		return nil, apierr.Unauthorized("OAuth token is not valid yet.")
	}
	verified := info.emailVerified
	if (verified != nil && !*verified) || (len(v.cfg.AllowedDomains) > 0 && (verified == nil || !*verified)) {
		return nil, apierr.Forbidden(notVerified)
	}
	// email when the answer has one, blank or not; username only when it has none.
	email := info.email
	if email == nil {
		email = info.username
	}
	if email == nil || strings.TrimSpace(*email) == "" {
		return nil, apierr.Forbidden("OAuth token lacks an e-mail claim to map to a person.")
	}
	if err := CheckEmailDomain(*email, v.cfg.AllowedDomains); err != nil {
		return nil, err
	}
	c := &claims{email: *email, agent: info.myllraAgent}
	if info.scope != nil {
		c.scopes = parseScopes(*info.scope)
	}
	return c, nil
}

// ---- reading the issuer's JSON as serde read it ----

// object reads a JSON document that must be an object, members by their exact names.
func object(body []byte) (map[string]jsonx.Value, error) {
	v, err := jsonx.Parse(body)
	if err != nil {
		return nil, err
	}
	obj, ok := v.AsObject()
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return obj, nil
}

// optString reads an Option<String>: missing or null is nil, a string is itself, anything else
// is an error.
func optString(obj map[string]jsonx.Value, name string) (*string, error) {
	v, present := obj[name]
	if !present || v.IsNull() {
		return nil, nil
	}
	s, ok := v.AsString()
	if !ok {
		return nil, fmt.Errorf("%s must be a string", name)
	}
	return &s, nil
}

// optI64 reads an Option<i64>: missing or null is nil, an integer that fits is itself, and a
// float or a wider integer is an error.
func optI64(obj map[string]jsonx.Value, name string) (*int64, error) {
	v, present := obj[name]
	if !present || v.IsNull() {
		return nil, nil
	}
	i, ok := v.AsI64()
	if !ok {
		return nil, fmt.Errorf("%s must be an integer", name)
	}
	return &i, nil
}

// formEncode is application/x-www-form-urlencoded as the form_urlencoded crate writes it (which
// reqwest's form() used): ASCII letters, digits and * - . _ stay, a space is +, and every other
// byte is %XX. net/url differs: it keeps ~ and escapes *.
func formEncode(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}
