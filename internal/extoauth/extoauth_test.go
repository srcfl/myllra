package extoauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jose"
	"github.com/srcfl/myllra/internal/jsonx"
)

var b64 = base64.RawURLEncoding

func ptr[T any](v T) *T { return &v }

// testNow is the clock of these tests.
var testNow = time.Unix(1_765_000_000, 0)

func testService() *core.Service {
	return core.New(core.Deps{Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return testNow }})
}

// testCfg is the Rust tests' test_cfg.
func testCfg() Config {
	return Config{
		Issuer:      "https://auth.example.com",
		Audience:    "https://myllra.example.com/mcp",
		MaxTokenAge: 3600 * time.Second,
		PublicURL:   "https://myllra.example.com",
	}
}

func newValidator(t *testing.T, cfg Config) *Validator {
	t.Helper()
	v, err := New(cfg, testService())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func payload(t *testing.T, claims map[string]any) jsonx.Value {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonx.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// wantAPIError fails unless err is the *apierr.Error with that status and message.
func wantAPIError(t *testing.T, what string, err error, status int, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Errorf("%s: %v, want %d %q", what, err, status, message)
		return
	}
	if e.Status != status || e.Message != message {
		t.Errorf("%s: %d %q, want %d %q", what, e.Status, e.Message, status, message)
	}
}

func goodClaims() map[string]any {
	now := testNow.Unix()
	return map[string]any{
		"iss":            "https://auth.example.com",
		"aud":            []any{"https://other.example", "https://myllra.example.com/mcp"},
		"iat":            now,
		"exp":            now + 300,
		"email":          "fredrik@example.com",
		"email_verified": true,
		"scope":          "openid myllra:read myllra:write",
	}
}

func with(base map[string]any, changes map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range changes {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// null is a claim that is there and null; nil in with() takes the claim away.
type null struct{}

func (null) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// claims_validation_checks_issuer_audience_expiry_and_lifetime
func TestClaimsValidationChecksIssuerAudienceExpiryAndLifetime(t *testing.T) {
	v := newValidator(t, testCfg())
	now := testNow.Unix()
	ok := goodClaims()
	parsed, err := v.checkClaims(payload(t, ok))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.email != "fredrik@example.com" || !slices.Equal(parsed.scopes, []string{"read", "write"}) {
		t.Fatalf("parsed %+v", parsed)
	}

	bad := map[string]map[string]any{
		"wrong issuer":       {"iss": "https://evil.example"},
		"wrong audience":     {"aud": "https://other.example"},
		"expired":            {"exp": now - 120},
		"too long lifetime":  {"exp": now + 7200},
		"unverified e-mail":  {"email_verified": false},
		"no e-mail":          {"email": nil},
		"no exp":             {"exp": nil},
		"no aud":             {"aud": nil},
		"no iss":             {"iss": nil},
		"not valid yet":      {"nbf": now + 31},
		"verified as string": {"email_verified": "true"},
	}
	for name, change := range bad {
		if _, err := v.checkClaims(payload(t, with(ok, change))); err == nil {
			t.Errorf("%s: passed", name)
		}
	}

	restricted := testCfg()
	restricted.AllowedDomains = []string{"sourceful.energy"}
	rv := newValidator(t, restricted)
	if _, err := rv.checkClaims(payload(t, ok)); err == nil {
		t.Error("an address outside the allowed domains passed")
	}
	domainOK := with(ok, map[string]any{"email": "fredrik@Sourceful.Energy"})
	if _, err := rv.checkClaims(payload(t, domainOK)); err != nil {
		t.Errorf("an allowed domain in other case: %v", err)
	}
	if _, err := rv.checkClaims(payload(t, with(domainOK, map[string]any{"email_verified": nil}))); err == nil {
		t.Error("no email_verified passed with allowed domains configured")
	}
}

// Every refusal has the Rust build's status and text, and the checks run in its order.
func TestClaimTexts(t *testing.T) {
	v := newValidator(t, testCfg())
	restricted := testCfg()
	restricted.AllowedDomains = []string{"sourceful.energy"}
	rv := newValidator(t, restricted)
	now := testNow.Unix()
	ok := goodClaims()

	cases := []struct {
		name    string
		v       *Validator
		claims  any
		status  int
		message string
	}{
		{"an array", v, []any{1}, 401, "Token payload must be a JSON object."},
		{"no iss", v, with(ok, map[string]any{"iss": nil}), 401, "Token is missing iss claim."},
		{"a numeric iss", v, with(ok, map[string]any{"iss": 7}), 401, "Token is missing iss claim."},
		{"another issuer", v, with(ok, map[string]any{"iss": "https://evil.example"}), 401, "Token issuer does not match."},
		{"no aud", v, with(ok, map[string]any{"aud": nil}), 401, "Token is missing aud claim."},
		{"a null aud", v, with(ok, map[string]any{"aud": null{}}), 401, "Token audience does not match."},
		{"a numeric aud", v, with(ok, map[string]any{"aud": 1}), 401, "Token audience does not match."},
		{"no exp", v, with(ok, map[string]any{"exp": nil}), 401, "Token is missing exp claim."},
		{"a float exp", v, with(ok, map[string]any{"exp": float64(now) + 0.5}), 401, "Token is missing exp claim."},
		{"expired at the skew", v, with(ok, map[string]any{"exp": now - 30}), 401, "Token has expired."},
		{"not yet", v, with(ok, map[string]any{"nbf": now + 31}), 401, "Token is not valid yet."},
		{"lifetime over", v, with(ok, map[string]any{"iat": now - 3301}), 401, "Token lifetime exceeds server maximum."},
		{"expired before lifetime", v, with(ok, map[string]any{"exp": now - 31, "iat": now - 9999}), 401, "Token has expired."},
		{"unverified", v, with(ok, map[string]any{"email_verified": false}), 403, "OAuth account e-mail is not verified."},
		{"verified null", v, with(ok, map[string]any{"email_verified": null{}}), 403, "OAuth account e-mail is not verified."},
		{"unverified before no e-mail", v, with(ok, map[string]any{"email_verified": false, "email": nil}), 403, "OAuth account e-mail is not verified."},
		{"no e-mail", v, with(ok, map[string]any{"email": nil}), 403, "Token is missing a verified email claim."},
		{"a blank e-mail", v, with(ok, map[string]any{"email": " \t"}), 403, "Token is missing a verified email claim."},
		{"a numeric e-mail", v, with(ok, map[string]any{"email": 5}), 403, "Token is missing a verified email claim."},
		{"no verified, domains on", rv, with(ok, map[string]any{"email_verified": nil}), 403, "OAuth account e-mail is not verified."},
		{"a malformed address", rv, with(ok, map[string]any{"email": "fredrik"}), 403, "OAuth account e-mail address is malformed."},
		{"another domain", rv, ok, 403, "OAuth account e-mail domain is not permitted on this server."},
	}
	for _, c := range cases {
		b, _ := json.Marshal(c.claims)
		p, err := jsonx.Parse(b)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.v.checkClaims(p)
		wantAPIError(t, c.name, err, c.status, c.message)
	}

	// What passes: the edges of the clock, issuer and audience with trailing slashes, the
	// server's own /mcp address beside another configured audience.
	passes := map[string]map[string]any{
		"exp just past the skew":   {"exp": now - 29, "iat": now - 600},
		"nbf at the skew":          {"nbf": now + 30},
		"lifetime at the maximum":  {"iat": now + 300 - 3600},
		"no iat":                   {"iat": nil},
		"a float iat":              {"iat": 1.5},
		"an issuer with slashes":   {"iss": "https://auth.example.com//"},
		"an audience with a slash": {"aud": "https://myllra.example.com/mcp/"},
		"no email_verified":        {"email_verified": nil},
	}
	for name, change := range passes {
		if _, err := v.checkClaims(payload(t, with(ok, change))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	other := testCfg()
	other.Audience = "api://myllra"
	ov := newValidator(t, other)
	for _, aud := range []any{"api://myllra", "https://myllra.example.com/mcp", []any{1, "api://myllra/"}} {
		if _, err := ov.checkClaims(payload(t, with(ok, map[string]any{"aud": aud}))); err != nil {
			t.Errorf("aud %v: %v", aud, err)
		}
	}
	if _, err := ov.checkClaims(payload(t, with(ok, map[string]any{"aud": "https://myllra.example.com"}))); err == nil {
		t.Error("the public address without /mcp passed as the audience")
	}
}

func TestClaimScopesAndAgent(t *testing.T) {
	v := newValidator(t, testCfg())
	ok := goodClaims()
	cases := []struct {
		name   string
		change map[string]any
		want   []string
	}{
		{"scope", map[string]any{"scope": "myllra:write openid myllra:read myllra:write"}, []string{"write", "read"}},
		{"old names", map[string]any{"scope": "myller:hooks myllra:hooks myller:agents"}, []string{"hooks", "agents"}},
		{"no myllra scope", map[string]any{"scope": "openid email profile"}, nil},
		{"scp when scope names none", map[string]any{"scope": "openid", "scp": []any{"myllra:channels", "myllra:read"}}, []string{"channels", "read"}},
		{"scp alone", map[string]any{"scope": nil, "scp": []any{"myllra:read"}}, []string{"read"}},
		{"scope wins over scp", map[string]any{"scope": "myllra:read", "scp": []any{"myllra:write"}}, []string{"read"}},
		// Entra ID sends scp as one space-separated string (#23).
		{"scp a string", map[string]any{"scope": nil, "scp": "access myllra:read"}, []string{"read"}},
		{"scp a string naming none", map[string]any{"scope": nil, "scp": "access openid"}, nil},
		{"scp a string when scope names none", map[string]any{"scope": "openid", "scp": "myllra:read myllra:hooks"}, []string{"read", "hooks"}},
		{"scope and scp null", map[string]any{"scope": null{}, "scp": null{}}, nil},
		// A claim that is there but cannot be read holds no scope, never all the agent's.
		{"a numeric scope", map[string]any{"scope": 1, "scp": []any{"myllra:write"}}, []string{}},
		{"an object scope", map[string]any{"scope": map[string]any{"myllra:write": true}}, []string{}},
		{"a numeric scp", map[string]any{"scope": nil, "scp": 7}, []string{}},
		{"a boolean scp", map[string]any{"scope": "openid", "scp": true}, []string{}},
		{"an object scp", map[string]any{"scope": nil, "scp": map[string]any{"myllra:read": true}}, []string{}},
		{"scp holding a non-string", map[string]any{"scope": nil, "scp": []any{"myllra:read", 3}}, []string{}},
		{"scp holding only a non-string", map[string]any{"scope": nil, "scp": []any{3}}, []string{}},
		{"scp an empty array", map[string]any{"scope": nil, "scp": []any{}}, nil},
		{"neither", map[string]any{"scope": nil}, nil},
		{"a scope Myllra lacks", map[string]any{"scope": "myllra:admin MYLLRA:read"}, nil},
	}
	for _, c := range cases {
		got, err := v.checkClaims(payload(t, with(ok, c.change)))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !slices.Equal(got.scopes, c.want) || (got.scopes == nil) != (c.want == nil) {
			t.Errorf("%s: scopes %#v, want %#v", c.name, got.scopes, c.want)
		}
	}
	got, err := v.checkClaims(payload(t, with(ok, map[string]any{"myllra_agent": "bot", "email": " fredrik@example.com "})))
	if err != nil || got.agent == nil || *got.agent != "bot" || got.email != " fredrik@example.com " {
		t.Errorf("agent and untrimmed e-mail: %+v, %v", got, err)
	}
	got, err = v.checkClaims(payload(t, with(ok, map[string]any{"myllra_agent": 1})))
	if err != nil || got.agent != nil {
		t.Errorf("a numeric myllra_agent: %+v, %v", got, err)
	}
}

func TestParseScopes(t *testing.T) {
	for raw, want := range map[string][]string{
		"":                                     nil,
		"openid":                               nil,
		"myllra:read":                          {"read"},
		"\tmyllra:read\u00a0myllra:write\n":    {"read", "write"},
		"myllra:agents myllra:channels":        {"agents", "channels"},
		"myller:read myllra:read":              {"read"},
		"myllra:read:extra myllra: myllraread": nil,
	} {
		got := parseScopes(raw)
		if !slices.Equal(got, want) || (got == nil) != (want == nil) {
			t.Errorf("%q: %#v, want %#v", raw, got, want)
		}
	}
}

func TestEmailDomain(t *testing.T) {
	for email, want := range map[string]string{
		"fredrik@sourceful.energy":    "sourceful.energy",
		"  fredrik@Sourceful.Energy ": "Sourceful.Energy",
		"fredrik":                     "",
		"@sourceful.energy":           "",
		"fredrik@":                    "",
		"a@b@c":                       "",
	} {
		got, ok := EmailDomain(email)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", email, got, ok, want)
		}
	}

	if err := CheckEmailDomain("anything", nil); err != nil {
		t.Errorf("no allowed domains: %v", err)
	}
	allowed := []string{"example.com", "sourceful.energy"}
	if err := CheckEmailDomain("fredrik@SOURCEFUL.energy", allowed); err != nil {
		t.Errorf("an allowed domain in capitals: %v", err)
	}
	wantAPIError(t, "malformed", CheckEmailDomain("fredrik", allowed), 403, "OAuth account e-mail address is malformed.")
	wantAPIError(t, "another domain", CheckEmailDomain("a@evil.example", allowed), 403,
		"OAuth account e-mail domain is not permitted on this server.")
	// Rust's eq_ignore_ascii_case folds only A-Z: the Kelvin sign is not a k.
	wantAPIError(t, "a Kelvin sign", CheckEmailDomain("a@example.\u212Aom", []string{"example.kom"}), 403,
		"OAuth account e-mail domain is not permitted on this server.")
}

func TestMetadata(t *testing.T) {
	v := newValidator(t, testCfg())
	got := string(jsonx.MustMarshal(v.Metadata()))
	want := `{"resource":"https://myllra.example.com/mcp","authorization_servers":["https://auth.example.com"],` +
		`"scopes_supported":["myllra:read","myllra:write","myllra:hooks","myllra:channels","myllra:agents"],` +
		`"bearer_methods_supported":["header"]}`
	if got != want {
		t.Errorf("metadata\n got %s\nwant %s", got, want)
	}
	if u := v.ResourceMetadataURL(); u != "https://myllra.example.com/.well-known/oauth-protected-resource" {
		t.Errorf("resource metadata URL %q", u)
	}
	if s := SupportedScopes(); !slices.Equal(s, []string{"read", "write", "hooks", "channels"}) {
		t.Errorf("supported scopes %v", s)
	}
}

func TestNewSettings(t *testing.T) {
	cfg := testCfg()
	cfg.Issuer = "https://auth.example.com/"
	cfg.Audience = ""
	cfg.MaxTokenAge = math.MaxInt64
	cfg.ClientID = ptr("client")
	cfg.ClientSecret = ptr("sekret-value")
	v := newValidator(t, cfg)
	if v.cfg.Issuer != "https://auth.example.com" || v.cfg.Audience != "https://myllra.example.com/mcp" {
		t.Errorf("issuer %q, audience %q", v.cfg.Issuer, v.cfg.Audience)
	}
	if v.maxAge != math.MaxInt64 {
		t.Errorf("a saturated max age is %d", v.maxAge)
	}
	for _, s := range []string{cfg.String(), v.String(), fmt.Sprint(cfg), fmt.Sprintf("%v", v)} {
		if strings.Contains(s, "sekret") || !strings.Contains(s, `client_secret: Some("[hidden]")`) {
			t.Errorf("settings print as %s", s)
		}
	}
	if v.cfg.MaxTokenAge != math.MaxInt64 {
		t.Error("New changed MaxTokenAge")
	}
	if _, err := New(testCfg(), nil); err != nil {
		t.Error(err)
	}
}

func TestRequestedAgent(t *testing.T) {
	claim := ptr("from-token")
	for _, c := range []struct {
		header, claim *string
		want          *string
	}{
		{nil, nil, nil},
		{nil, claim, claim},
		{ptr("  "), claim, claim},
		{ptr(" bot "), claim, ptr("bot")},
		{ptr("bot"), nil, ptr("bot")},
		{nil, ptr(""), ptr("")},
	} {
		got := requestedAgent(c.header, c.claim)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("header %v, claim %v: %v", c.header, c.claim, got)
		}
	}
}

func TestFormEncode(t *testing.T) {
	for in, want := range map[string]string{
		"opaque-pq-token-123": "opaque-pq-token-123",
		"a b*-._~!@/+=&%":     "a+b*-._%7E%21%40%2F%2B%3D%26%25",
		"åß":                  "%C3%A5%C3%9F",
		"":                    "",
	} {
		if got := formEncode(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		if back, err := url.QueryUnescape(formEncode(in)); err != nil || back != in {
			t.Errorf("%q does not read back: %q, %v", in, back, err)
		}
	}
}

// ---- against an identity provider ----

// idp is a mock identity provider, as tests/oauth.rs's MockIdp: discovery, a key set with an
// ES256 and an EdDSA key, and RFC 7662 introspection of the tokens it was told about.
type idp struct {
	*httptest.Server
	ec *ecdsa.PrivateKey
	ed ed25519.PrivateKey

	mu     sync.Mutex
	opaque map[string]string
	// discovery is the body of the discovery document; "" serves the full one.
	discovery       string
	discoveryStatus int
	jwksStatus      int
	// introspected are the requests the introspection endpoint got.
	introspected []*http.Request
	forms        []url.Values
	introStatus  int

	discoveries, jwksFetches atomic.Int32
}

func newIdP(t *testing.T) *idp {
	t.Helper()
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{ec: ec, ed: ed, opaque: map[string]string{}, discoveryStatus: 200, jwksStatus: 200, introStatus: 200}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		p.discoveries.Add(1)
		p.mu.Lock()
		body, status := p.discovery, p.discoveryStatus
		p.mu.Unlock()
		if body == "" {
			body = fmt.Sprintf(`{"issuer":%q,"jwks_uri":%q,"introspection_endpoint":%q}`, p.URL, p.URL+"/jwks.json", p.URL+"/introspect")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("GET /jwks.json", func(w http.ResponseWriter, r *http.Request) {
		p.jwksFetches.Add(1)
		p.mu.Lock()
		status := p.jwksStatus
		p.mu.Unlock()
		point, _ := p.ec.PublicKey.Bytes()
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"keys":[{"kid":"ec-1","kty":"EC","use":"sig","alg":"ES256","crv":"P-256","x":%q,"y":%q},`+
			`{"kid":"ed-1","kty":"OKP","use":"sig","alg":"EdDSA","crv":"Ed25519","x":%q}]}`,
			b64.EncodeToString(point[1:33]), b64.EncodeToString(point[33:]), b64.EncodeToString(p.ed.Public().(ed25519.PublicKey)))
	})
	mux.HandleFunc("POST /introspect", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		p.mu.Lock()
		p.introspected = append(p.introspected, r.Clone(context.Background()))
		p.forms = append(p.forms, r.PostForm)
		body, ok := p.opaque[r.PostForm.Get("token")]
		status := p.introStatus
		p.mu.Unlock()
		if !ok {
			body = `{"active":false}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

func (p *idp) sign(t *testing.T, alg string, claims map[string]any) string {
	t.Helper()
	header := map[string]any{"alg": alg, "kid": "ec-1", "typ": "JWT"}
	if alg == "EdDSA" {
		header["kid"] = "ed-1"
	}
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	input := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	var sig []byte
	if alg == "EdDSA" {
		sig = ed25519.Sign(p.ed, []byte(input))
	} else {
		h := crypto.SHA256.New()
		h.Write([]byte(input))
		r, s, err := ecdsa.Sign(rand.Reader, p.ec, h.Sum(nil))
		if err != nil {
			t.Fatal(err)
		}
		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	}
	return input + "." + b64.EncodeToString(sig)
}

func (p *idp) register(token string, body map[string]any) {
	b, _ := json.Marshal(body)
	p.mu.Lock()
	p.opaque[token] = string(b)
	p.mu.Unlock()
}

func (p *idp) set(f func(p *idp)) {
	p.mu.Lock()
	f(p)
	p.mu.Unlock()
}

func idpCfg(p *idp) Config {
	return Config{
		Issuer:      p.URL,
		Audience:    "http://myllra.test/mcp",
		MaxTokenAge: DefaultMaxTokenAge,
		PublicURL:   "http://myllra.test",
	}
}

func idpClaims(p *idp) map[string]any {
	now := testNow.Unix()
	return map[string]any{
		"iss": p.URL, "aud": "http://myllra.test/mcp", "iat": now, "exp": now + 600,
		"email": "fredrik@sourceful.energy", "email_verified": true,
		"scope": "openid email myllra:read myllra:write",
	}
}

// The steps of tests/oauth.rs that need no database: JWTs of both kinds through discovery, a
// wrong audience, and opaque introspection.
func TestJWTsAndIntrospectionAgainstAnIdP(t *testing.T) {
	p := newIdP(t)
	v := newValidator(t, idpCfg(p))
	ctx := context.Background()

	got, err := v.verifyJWT(ctx, p.sign(t, "ES256", idpClaims(p)))
	if err != nil || got.email != "fredrik@sourceful.energy" || !slices.Equal(got.scopes, []string{"read", "write"}) {
		t.Fatalf("ES256: %+v, %v", got, err)
	}
	got, err = v.verifyJWT(ctx, p.sign(t, "EdDSA", with(idpClaims(p), map[string]any{"scope": "openid myllra:read"})))
	if err != nil || !slices.Equal(got.scopes, []string{"read"}) {
		t.Fatalf("EdDSA: %+v, %v", got, err)
	}
	if n := p.discoveries.Load(); n != 1 {
		t.Errorf("%d discoveries, want 1", n)
	}
	if n := p.jwksFetches.Load(); n != 1 {
		t.Errorf("%d key set fetches, want 1", n)
	}
	_, err = v.verifyJWT(ctx, p.sign(t, "ES256", with(idpClaims(p), map[string]any{"aud": "https://other.example/mcp"})))
	wantAPIError(t, "wrong audience", err, 401, "Token audience does not match.")

	p.register("opaque-pq-token-123", with(idpClaims(p), map[string]any{"active": true, "scope": "myllra:read"}))
	got, err = v.introspect(ctx, "opaque-pq-token-123")
	if err != nil || got.email != "fredrik@sourceful.energy" || !slices.Equal(got.scopes, []string{"read"}) {
		t.Fatalf("introspection: %+v, %v", got, err)
	}
	if n := p.discoveries.Load(); n != 1 {
		t.Errorf("%d discoveries after introspection, want 1: the endpoint was found the first time", n)
	}
	_, err = v.introspect(ctx, "unknown")
	wantAPIError(t, "an unknown opaque token", err, 401, "OAuth token is inactive or revoked.")

	// A forged token is refused. The set was fetched less than a minute ago, so it is not
	// fetched again for it (jose.RefetchInterval), however many come.
	forged := p.sign(t, "ES256", idpClaims(p))
	forged = forged[:strings.LastIndex(forged, ".")] + "." + b64.EncodeToString(make([]byte, 64))
	for range 20 {
		_, err = v.verifyJWT(ctx, forged)
		wantAPIError(t, "a forged token", err, 401, "Token signature could not be verified.")
	}
	if n := p.jwksFetches.Load(); n != 1 {
		t.Errorf("%d key set fetches after forged tokens, want 1", n)
	}
	_, err = v.verifyJWT(ctx, "a.b.c")
	wantAPIError(t, "garbage", err, 401, "Invalid token header encoding.")
	_, err = v.verifyJWT(ctx, b64.EncodeToString([]byte("nope"))+".b.c")
	wantAPIError(t, "a header that is not JSON", err, 401, "Invalid token header JSON.")
}

func TestKeySetFailures(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	token := p.sign(t, "ES256", idpClaims(p))

	cases := []struct {
		name    string
		set     func(p *idp)
		message string
	}{
		{"discovery answers 500", func(p *idp) { p.discoveryStatus = 500 }, "OAuth issuer metadata endpoint returned an error."},
		{"discovery is not JSON", func(p *idp) { p.discovery = "<html>" }, "OAuth issuer metadata is invalid JSON."},
		{"discovery has a numeric jwks_uri", func(p *idp) { p.discovery = `{"jwks_uri":1}` }, "OAuth issuer metadata is invalid JSON."},
		{"discovery has no jwks_uri", func(p *idp) { p.discovery = `{"jwks_uri":null}` }, "OAuth issuer discovery provided no jwks_uri."},
		{"the key set answers 503", func(p *idp) { p.jwksStatus = 503 }, "OAuth JWKS endpoint returned an error."},
	}
	for _, c := range cases {
		p.set(func(p *idp) {
			p.discovery, p.discoveryStatus, p.jwksStatus = "", 200, 200
			c.set(p)
		})
		v := newValidator(t, idpCfg(p))
		_, err := v.verifyJWT(ctx, token)
		wantAPIError(t, c.name, err, 503, c.message)
	}
	p.set(func(p *idp) { p.discovery, p.discoveryStatus, p.jwksStatus = `{"jwks_uri":"`+p.URL+`/nope"}`, 200, 200 })
	_, err := newValidator(t, idpCfg(p)).verifyJWT(ctx, token)
	wantAPIError(t, "a key set address that answers 404", err, 503, "OAuth JWKS endpoint returned an error.")

	// Discovery that found nothing stands for DiscoveryTTL, then runs again on the next token.
	p.set(func(p *idp) { p.discovery = `{}` })
	v := newValidator(t, idpCfg(p))
	at := testNow
	v.svc.Now = func() time.Time { return at }
	before := p.discoveries.Load()
	for range 3 {
		_, err := v.verifyJWT(ctx, token)
		wantAPIError(t, "no jwks_uri", err, 503, "OAuth issuer discovery provided no jwks_uri.")
	}
	at = at.Add(DiscoveryTTL)
	_, err = v.verifyJWT(ctx, token)
	wantAPIError(t, "no jwks_uri", err, 503, "OAuth issuer discovery provided no jwks_uri.")
	if n := p.discoveries.Load() - before; n != 2 {
		t.Errorf("%d discoveries for four tokens across %v, want 2", n, DiscoveryTTL)
	}

	// A key set that is not one.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[{"kid":"x"}]}`))
	}))
	defer bad.Close()
	cfg := idpCfg(p)
	cfg.JWKSURL = ptr(bad.URL)
	_, err = newValidator(t, cfg).verifyJWT(ctx, token)
	wantAPIError(t, "a key without kty", err, 503, "OAuth JWKS endpoint returned invalid JSON.")

	// Unreachable: the issuer, and a configured key set address.
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	cfg = idpCfg(p)
	cfg.Issuer = gone.URL
	_, err = newValidator(t, cfg).verifyJWT(ctx, token)
	wantAPIError(t, "an issuer that is gone", err, 503, "Could not reach the OAuth issuer metadata endpoint.")
	cfg = idpCfg(p)
	cfg.JWKSURL = ptr(gone.URL + "/jwks.json")
	before = p.discoveries.Load()
	_, err = newValidator(t, cfg).verifyJWT(ctx, token)
	wantAPIError(t, "a key set that is gone", err, 503, "Could not reach the OAuth JWKS endpoint.")
	if p.discoveries.Load() != before {
		t.Error("a configured key set address still ran discovery")
	}
}

func TestIntrospectionRequest(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	p.register("tok en~*", with(idpClaims(p), map[string]any{"active": true}))

	// With an id and a secret: HTTP Basic, and only the token in the form.
	cfg := idpCfg(p)
	cfg.IntrospectionURL = ptr(p.URL + "/introspect")
	cfg.ClientID = ptr("myllra")
	cfg.ClientSecret = ptr("s3cret")
	if _, err := newValidator(t, cfg).introspect(ctx, "tok en~*"); err != nil {
		t.Fatal(err)
	}
	// With only an id: client_id in the form.
	cfg.ClientSecret = nil
	if _, err := newValidator(t, cfg).introspect(ctx, "tok en~*"); err != nil {
		t.Fatal(err)
	}
	// With neither.
	cfg.ClientID = nil
	if _, err := newValidator(t, cfg).introspect(ctx, "tok en~*"); err != nil {
		t.Fatal(err)
	}
	if n := p.discoveries.Load(); n != 0 {
		t.Errorf("a configured endpoint ran discovery %d times", n)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.introspected) != 3 {
		t.Fatalf("%d introspections", len(p.introspected))
	}
	user, pass, ok := p.introspected[0].BasicAuth()
	if !ok || user != "myllra" || pass != "s3cret" {
		t.Errorf("basic auth %q %q %v", user, pass, ok)
	}
	for i, want := range []url.Values{
		{"token": {"tok en~*"}},
		{"token": {"tok en~*"}, "client_id": {"myllra"}},
		{"token": {"tok en~*"}},
	} {
		r := p.introspected[i]
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("request %d: Content-Type %q", i, ct)
		}
		if i > 0 && r.Header.Get("Authorization") != "" {
			t.Errorf("request %d has Authorization", i)
		}
		if fmt.Sprint(p.forms[i]) != fmt.Sprint(want) {
			t.Errorf("request %d: form %v, want %v", i, p.forms[i], want)
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "myllra/") {
			t.Errorf("request %d: User-Agent %q", i, r.Header.Get("User-Agent"))
		}
	}
}

func TestIntrospectionAnswers(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	now := testNow.Unix()
	base := with(idpClaims(p), map[string]any{"active": true})
	cfg := idpCfg(p)
	v := newValidator(t, cfg)
	restricted := idpCfg(p)
	restricted.AllowedDomains = []string{"sourceful.energy"}
	rv := newValidator(t, restricted)

	cases := []struct {
		name    string
		v       *Validator
		body    any
		status  int
		message string
	}{
		{"inactive", v, with(base, map[string]any{"active": false}), 401, "OAuth token is inactive or revoked."},
		{"no active", v, with(base, map[string]any{"active": nil}), 401, "OAuth introspection returned invalid JSON."},
		{"active as a string", v, with(base, map[string]any{"active": "true"}), 401, "OAuth introspection returned invalid JSON."},
		{"a float exp", v, with(base, map[string]any{"exp": 1.5}), 401, "OAuth introspection returned invalid JSON."},
		{"an exp past i64", v, json.RawMessage(`{"active":true,"exp":9223372036854775808}`), 401, "OAuth introspection returned invalid JSON."},
		{"a numeric email", v, with(base, map[string]any{"email": 1}), 401, "OAuth introspection returned invalid JSON."},
		{"email_verified as a string", v, with(base, map[string]any{"email_verified": "yes"}), 401, "OAuth introspection returned invalid JSON."},
		{"an array", v, []any{}, 401, "OAuth introspection returned invalid JSON."},
		{"another issuer", v, with(base, map[string]any{"iss": "https://evil.example"}), 401, "OAuth token issuer does not match."},
		{"another audience", v, with(base, map[string]any{"aud": []any{"x"}}), 401, "OAuth token audience does not match."},
		{"expired", v, with(base, map[string]any{"exp": now - 30}), 401, "OAuth token has expired."},
		{"lifetime over", v, with(base, map[string]any{"iat": now + 600 - 3601}), 401, "OAuth token lifetime exceeds server limit."},
		{"not yet", v, with(base, map[string]any{"nbf": now + 31}), 401, "OAuth token is not valid yet."},
		{"unverified", v, with(base, map[string]any{"email_verified": false}), 403, "OAuth account e-mail is not verified."},
		{"no verified, domains on", rv, with(base, map[string]any{"email_verified": nil}), 403, "OAuth account e-mail is not verified."},
		{"no address", v, with(base, map[string]any{"email": nil}), 403, "OAuth token lacks an e-mail claim to map to a person."},
		{"a blank email, a username", v, with(base, map[string]any{"email": " ", "username": "fredrik@sourceful.energy"}), 403, "OAuth token lacks an e-mail claim to map to a person."},
		{"another domain", rv, with(base, map[string]any{"email": "a@evil.example"}), 403, "OAuth account e-mail domain is not permitted on this server."},
	}
	for i, c := range cases {
		token := fmt.Sprintf("opaque-%d", i)
		b, _ := json.Marshal(c.body)
		p.set(func(p *idp) { p.opaque[token] = string(b) })
		_, err := c.v.introspect(ctx, token)
		wantAPIError(t, c.name, err, c.status, c.message)
	}

	passes := map[string]map[string]any{
		"only active and an e-mail":  {"iss": nil, "aud": nil, "exp": nil, "iat": nil, "scope": nil, "email_verified": nil},
		"a null aud":                 {"aud": null{}},
		"an iat with no exp":         {"exp": nil, "iat": now - 999999},
		"an issuer with a slash":     {"iss": p.URL + "/"},
		"a username":                 {"email": nil, "username": "fredrik@sourceful.energy"},
		"unknown members":            {"client_id": 7, "token_type": []any{}},
		"null members":               {"iss": null{}, "exp": null{}, "email_verified": null{}, "myllra_agent": null{}},
		"the server's own audience":  {"aud": "http://myllra.test/mcp/"},
		"a myllra_agent and a scope": {"myllra_agent": "bot", "scope": "myllra:hooks"},
	}
	i := 0
	for name, change := range passes {
		i++
		token := fmt.Sprintf("pass-%d", i)
		p.register(token, with(base, change))
		got, err := v.introspect(ctx, token)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.email != "fredrik@sourceful.energy" {
			t.Errorf("%s: e-mail %q", name, got.email)
		}
	}
	p.register("agent", with(base, map[string]any{"myllra_agent": "bot", "scope": "openid"}))
	got, err := v.introspect(ctx, "agent")
	if err != nil || got.agent == nil || *got.agent != "bot" || got.scopes != nil {
		t.Errorf("myllra_agent and no myllra scope: %+v, %v", got, err)
	}

	p.set(func(p *idp) { p.introStatus = 400 })
	_, err = v.introspect(ctx, "agent")
	wantAPIError(t, "a 400 answer", err, 401, "OAuth token introspection failed.")
	p.set(func(p *idp) { p.introStatus = 200 })
	p.set(func(p *idp) { p.opaque["html"] = "<html>" })
	_, err = v.introspect(ctx, "html")
	wantAPIError(t, "an answer that is not JSON", err, 401, "OAuth introspection returned invalid JSON.")
}

func TestIntrospectionEndpointFailures(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)

	// Discovery that fails, or names no endpoint, means opaque tokens are off: never a 503.
	for _, set := range []func(p *idp){
		func(p *idp) { p.discoveryStatus = 500 },
		func(p *idp) { p.discovery = "nope" },
		func(p *idp) { p.discovery = `{"jwks_uri":"x"}` },
	} {
		p.set(func(p *idp) {
			p.discovery, p.discoveryStatus = "", 200
			set(p)
		})
		_, err := newValidator(t, idpCfg(p)).introspect(ctx, "opaque")
		wantAPIError(t, "no endpoint", err, 401, "Opaque OAuth tokens are not configured on this server.")
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	cfg := idpCfg(p)
	cfg.Issuer = gone.URL
	_, err := newValidator(t, cfg).introspect(ctx, "opaque")
	wantAPIError(t, "an issuer that is gone", err, 401, "Opaque OAuth tokens are not configured on this server.")

	cfg = idpCfg(p)
	cfg.IntrospectionURL = ptr(gone.URL + "/introspect")
	_, err = newValidator(t, cfg).introspect(ctx, "opaque")
	wantAPIError(t, "an endpoint that is gone", err, 503, "Could not reach the OAuth introspection endpoint.")

	// Discovery for opaque tokens also finds the key set, and the other way round.
	p.set(func(p *idp) { p.discovery, p.discoveryStatus = "", 200 })
	v := newValidator(t, idpCfg(p))
	p.register("opaque", with(idpClaims(p), map[string]any{"active": true}))
	if _, err := v.introspect(ctx, "opaque"); err != nil {
		t.Fatal(err)
	}
	before := p.discoveries.Load()
	if _, err := v.verifyJWT(ctx, p.sign(t, "ES256", idpClaims(p))); err != nil {
		t.Fatal(err)
	}
	if p.discoveries.Load() != before {
		t.Error("the key set address was discovered twice")
	}
}

// What OIDC discovery answered stands for a while, so tokens the issuer cannot know, a stream of
// opaque ones on a server without introspection above all, cost it one discovery request in that
// time rather than one each: DiscoveryTTL for metadata that lacks an endpoint, DiscoveryRetry for
// a discovery that failed. Tokens that come at once share one discovery.
func TestDiscoveryStands(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	notConfigured := "Opaque OAuth tokens are not configured on this server."

	// Metadata with a key set and no introspection endpoint.
	p.set(func(p *idp) { p.discovery = fmt.Sprintf(`{"jwks_uri":%q}`, p.URL+"/jwks.json") })
	v := newValidator(t, idpCfg(p))
	at := testNow
	v.svc.Now = func() time.Time { return at }
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Authenticate(ctx, fmt.Sprintf("opaque-%d", i), nil, "default")
			wantAPIError(t, "an opaque token at once", err, 401, notConfigured)
		}()
	}
	wg.Wait()
	if n := p.discoveries.Load(); n != 1 {
		t.Fatalf("%d discoveries for 20 opaque tokens at once, want 1", n)
	}
	// The key set it found stays found; a JWT costs no discovery.
	if _, err := v.verifyJWT(ctx, p.sign(t, "ES256", idpClaims(p))); err != nil {
		t.Fatal(err)
	}
	at = at.Add(DiscoveryTTL - time.Second)
	for i := range 20 {
		_, err := v.Authenticate(ctx, fmt.Sprintf("later-%d", i), nil, "default")
		wantAPIError(t, "an opaque token later", err, 401, notConfigured)
	}
	if n := p.discoveries.Load(); n != 1 {
		t.Fatalf("%d discoveries within %v, want 1", n, DiscoveryTTL)
	}
	// Once it has run out, the issuer is asked again, and an endpoint it names now is used.
	p.set(func(p *idp) { p.discovery = "" })
	p.register("opaque", with(idpClaims(p), map[string]any{"active": true}))
	at = at.Add(time.Second)
	if _, err := v.introspect(ctx, "opaque"); err != nil {
		t.Fatalf("after %v: %v", DiscoveryTTL, err)
	}
	if n := p.discoveries.Load(); n != 2 {
		t.Fatalf("%d discoveries after %v, want 2", n, DiscoveryTTL)
	}

	// A discovery that failed stands for DiscoveryRetry, for either kind of token.
	p.set(func(p *idp) { p.discoveryStatus = 500 })
	v = newValidator(t, idpCfg(p))
	at = testNow
	v.svc.Now = func() time.Time { return at }
	before := p.discoveries.Load()
	token := p.sign(t, "ES256", idpClaims(p))
	for range 10 {
		_, err := v.introspect(ctx, "opaque")
		wantAPIError(t, "opaque, discovery failed", err, 401, notConfigured)
		_, err = v.verifyJWT(ctx, token)
		wantAPIError(t, "a JWT, discovery failed", err, 503, "OAuth issuer metadata endpoint returned an error.")
	}
	if n := p.discoveries.Load() - before; n != 1 {
		t.Fatalf("%d discoveries while it fails, want 1", n)
	}
	p.set(func(p *idp) { p.discoveryStatus = 200 })
	at = at.Add(DiscoveryRetry - time.Second)
	_, err := v.verifyJWT(ctx, token)
	wantAPIError(t, "a JWT within the retry", err, 503, "OAuth issuer metadata endpoint returned an error.")
	at = at.Add(time.Second)
	if _, err := v.verifyJWT(ctx, token); err != nil {
		t.Fatalf("after %v: %v", DiscoveryRetry, err)
	}
	if n := p.discoveries.Load() - before; n != 2 {
		t.Fatalf("%d discoveries after %v, want 2", n, DiscoveryRetry)
	}
}

// A bearer token longer than jose.MaxTokenBytes is refused before it is decoded or sent to the
// issuer, whether it looks like a JWT or not; one at the limit goes on as any other.
func TestAuthenticateRefusesALongToken(t *testing.T) {
	ctx := context.Background()
	p := newIdP(t)
	v := newValidator(t, idpCfg(p))
	header := b64.EncodeToString([]byte(strings.Repeat("[", 1<<20)))
	for name, token := range map[string]string{
		"a JWT whose header is a million [": header + ".x.x",
		"an opaque token":                   strings.Repeat("a", jose.MaxTokenBytes+1),
	} {
		_, err := v.Authenticate(ctx, token, nil, "default")
		wantAPIError(t, name, err, 401, "Bearer token is too long.")
	}
	p.mu.Lock()
	introspected := len(p.introspected)
	p.mu.Unlock()
	if d, k := p.discoveries.Load(), p.jwksFetches.Load(); d != 0 || k != 0 || introspected != 0 {
		t.Fatalf("long tokens reached the issuer: %d discoveries, %d key set fetches, %d introspections", d, k, introspected)
	}

	_, err := v.Authenticate(ctx, strings.Repeat("a", jose.MaxTokenBytes), nil, "default")
	wantAPIError(t, "an opaque token at the limit", err, 401, "OAuth token is inactive or revoked.")
}

// A request whose context ends while the issuer is slow gets the context's error, which the edge
// turns into its timeout answer, rather than a claim that the issuer is unreachable.
func TestContextEnds(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the body first, so the server notices when the client hangs up.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer slow.Close()
	cfg := testCfg()
	cfg.Issuer = slow.URL
	v := newValidator(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := v.introspect(ctx, "opaque")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("introspection: %v", err)
	}
	cfg.IntrospectionURL = ptr(slow.URL)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	_, err = newValidator(t, cfg).introspect(ctx2, "opaque")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("introspection at a slow endpoint: %v", err)
	}
	if got := apierr.Classify(err, slog.New(slog.DiscardHandler)); got.Status != 503 || got.Message != apierr.RequestTooSlow {
		t.Errorf("classified as %d %q", got.Status, got.Message)
	}
}
