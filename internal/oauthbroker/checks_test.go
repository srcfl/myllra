package oauthbroker

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/mentions"
)

// Rust: redirect_uri_validation_allows_https_and_loopback_only
func TestRedirectURIValidationAllowsHTTPSAndLoopbackOnly(t *testing.T) {
	for _, ok := range []string{
		"https://claude.ai/api/mcp/auth_callback",
		"http://127.0.0.1:43210/callback",
		"http://localhost:8080/cb",
		"http://[::1]:9000/cb",
		"http://127.0.0.1/callback",
	} {
		if err := validateRedirectURI(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://example.com/cb",
		"http://0.0.0.0:8080/cb",
		"javascript:alert(1)",
		"https://example.com/cb#frag",
		"https://user:pass@example.com/cb",
	} {
		if err := validateRedirectURI(bad); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

// The words of each refusal, as the client sees them.
func TestRedirectURIRefusalsSayWhy(t *testing.T) {
	for uri, want := range map[string]string{
		"not a url":                              "redirect_uri is not a valid URL.",
		"https://example.com/cb#":                "redirect_uri must not contain credentials or a fragment.",
		"https://u@example.com/cb":               "redirect_uri must not contain credentials or a fragment.",
		"http://example.com/cb":                  "HTTP redirect_uris must use a loopback host (127.0.0.1, localhost, or [::1]).",
		"javascript:alert(1)":                    "redirect_uri must use https:// or a loopback http:// URL.",
		"https://ok.example/\x01":                "redirect_uri must not contain NUL or control characters.",
		"https://x/" + strings.Repeat("a", 2048): "redirect_uri must be at most 2048 characters.",
	} {
		err := validateRedirectURI(uri)
		var oe *oauthError
		if !errors.As(err, &oe) || oe.code != "invalid_redirect_uri" || oe.description != want || oe.status != http.StatusBadRequest {
			t.Errorf("%.40q: %v, want %q", uri, err, want)
		}
	}
}

// Rust: only_the_cli_gets_a_named_agent_without_the_page
func TestOnlyTheCliGetsANamedAgentWithoutThePage(t *testing.T) {
	cli := "https://myllra.example.com/oauth/cli-callback"
	for _, direct := range []string{
		"http://127.0.0.1:43210/callback",
		"http://localhost:8080/cb",
		"http://LOCALHOST:8080/cb",
		"http://[::1]:9000/cb",
	} {
		if !isCLIRedirect(direct) {
			t.Errorf("%s is not the CLI", direct)
		}
	}
	for _, confirmed := range []string{
		cli,
		"https://claude.ai/api/mcp/auth_callback",
		"https://127.0.0.1:43210/callback",
		"https://localhost/cb",
		"http://localhost.evil.example/cb",
		"http://127.0.0.1.nip.io/cb",
		"https://myllra.example.com/oauth/cli-callback/x",
		"https://evil.example/oauth/cli-callback",
		"http://localhost@evil.example/cb",
		"not a url",
	} {
		if isCLIRedirect(confirmed) {
			t.Errorf("%s is the CLI", confirmed)
		}
	}
}

// Rust: resource_validation_checks_origin_and_base
func TestResourceValidationChecksOriginAndBase(t *testing.T) {
	for _, c := range [][2]string{
		{"https://myllra.example.com", "https://myllra.example.com"},
		{"https://myllra.example.com/mcp", "https://myllra.example.com"},
		{"http://localhost:8787/mcp", "http://localhost:8787"},
		{"https://myllra.example.com/sub/mcp", "https://myllra.example.com/sub"},
		{"https://MYLLRA.example.com:443/mcp/", "https://myllra.example.com"},
	} {
		if err := validateResource(c[0], c[1]); err != nil {
			t.Errorf("%s under %s: %v", c[0], c[1], err)
		}
	}
	for _, c := range [][2]string{
		{"https://evil.example.com/mcp", "https://myllra.example.com"},
		{"http://myllra.example.com/mcp", "https://myllra.example.com"},
		{"https://myllra.example.com/other", "https://myllra.example.com/sub"},
		{"https://myllra.example.com/subx", "https://myllra.example.com/sub"},
		{"https://myllra.example.com/mcp?x=1", "https://myllra.example.com"},
		{"https://myllra.example.com:8443/mcp", "https://myllra.example.com"},
	} {
		if err := validateResource(c[0], c[1]); err == nil {
			t.Errorf("%s under %s was taken", c[0], c[1])
		}
	}
}

// Rust: email_to_handle_sanitizes_and_bounds
func TestEmailToHandleSanitizesAndBounds(t *testing.T) {
	ported(t, func() {
		if got := baseHandleFromEmail("Fredrik.Svensson@sourceful.energy"); got != "fredrik-svensson" {
			t.Errorf("got %q", got)
		}
		if got := baseHandleFromEmail("___@sourceful.energy"); got != "user" {
			t.Errorf("got %q", got)
		}
		h := baseHandleFromEmail(strings.Repeat("a", 40) + "@sourceful.energy")
		if len(h) > 27 || !mentions.IsHandle(h) {
			t.Errorf("got %q", h)
		}
		for email, want := range map[string]string{
			" Ann..B++c-@x.example ": "ann-b-c",
			"no-at-sign":             "user",
			"Ünïcode.Ök@x":           "n-code-k",
			"a@b@c":                  "a",
		} {
			if got := baseHandleFromEmail(email); got != want {
				t.Errorf("baseHandleFromEmail(%q) = %q, want %q", email, got, want)
			}
		}
	})
}

// Rust: token_request_parses_form_and_json
func TestTokenRequestParsesFormAndJSON(t *testing.T) {
	h := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	req, err := parseTokenRequest(h, []byte("grant_type=authorization_code&code=abc%2B123&scope=read+write"))
	if err != nil {
		t.Fatal(err)
	}
	if req.GrantType != "authorization_code" || deref(req.Code) != "abc+123" || deref(req.Scope) != "read write" {
		t.Errorf("%+v", req)
	}
	ported(t, func() {
		hj := http.Header{"Content-Type": {"application/json"}}
		reqj, err := parseTokenRequest(hj, []byte(`{"grant_type":"refresh_token","refresh_token":"myllra_or_xyz"}`))
		if err != nil {
			t.Fatal(err)
		}
		if reqj.GrantType != "refresh_token" || deref(reqj.RefreshToken) != "myllra_or_xyz" {
			t.Errorf("%+v", reqj)
		}
	})
}

// A form's last value of a field wins, and a body that is no UTF-8 is refused.
func TestTokenRequestFormDetails(t *testing.T) {
	req, err := parseTokenRequest(http.Header{}, []byte("code=a&code=b&unknown=1&resource=%E2%9C%93#x"))
	if err != nil {
		t.Fatal(err)
	}
	if deref(req.Code) != "b" || deref(req.Resource) != "✓" || req.GrantType != "" {
		t.Errorf("%+v", req)
	}
	_, err = parseTokenRequest(http.Header{}, []byte{'a', '=', 0xff})
	var oe *oauthError
	if !errors.As(err, &oe) || oe.description != "Token request body must be UTF-8." {
		t.Errorf("got %v", err)
	}
	// Without a content type, a body that starts with '{' is JSON.
	ported(t, func() {
		_, err = parseTokenRequest(http.Header{}, []byte(" \n{nope"))
		if !errors.As(err, &oe) || oe.description != "Malformed JSON token request body." {
			t.Errorf("got %v", err)
		}
	})
}

func googleConfig() Config {
	return Config{
		ClientID:       "google-client-123",
		AllowedDomains: []string{"sourceful.energy"},
		AutoProvision:  true,
		IssuerURL:      DefaultIssuerURL,
		AuthURL:        DefaultAuthURL,
		TokenURL:       DefaultTokenURL,
		JWKSURL:        DefaultJWKSURL,
		PublicURL:      "https://myllra.example.com",
	}
}

func claims(t *testing.T, fields map[string]any) jsonx.Value {
	t.Helper()
	v, err := jsonx.ValueOf(fields)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func validClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss":            "https://accounts.google.com",
		"aud":            "google-client-123",
		"nonce":          "n-123",
		"iat":            now.Unix(),
		"exp":            now.Unix() + 300,
		"email":          "fredrik@sourceful.energy",
		"email_verified": true,
		"name":           "Fredrik",
	}
}

// Rust: google_id_claims_check_iss_aud_nonce_exp_email_and_domain
func TestGoogleIDClaimsCheckIssAudNonceExpEmailAndDomain(t *testing.T) {
	ported(t, func() {
		cfg := googleConfig()
		now := time.Now()
		id, err := checkGoogleClaims(claims(t, validClaims(now)), &cfg, "n-123", now)
		if err != nil {
			t.Fatal(err)
		}
		if id.email != "fredrik@sourceful.energy" || deref(id.name) != "Fredrik" {
			t.Errorf("%+v", id)
		}
		if _, err := checkGoogleClaims(claims(t, validClaims(now)), &cfg, "wrong-nonce", now); err == nil {
			t.Error("a wrong nonce was taken")
		}
		for field, value := range map[string]any{
			"email":          "user@gmail.com",
			"email_verified": false,
			"aud":            "other-client",
		} {
			c := validClaims(now)
			c[field] = value
			if _, err := checkGoogleClaims(claims(t, c), &cfg, "n-123", now); err == nil {
				t.Errorf("%s = %v was taken", field, value)
			}
		}
	})
}

// Each claim check and its words; the order of the checks decides which one a token fails.
func TestGoogleIDClaimRefusals(t *testing.T) {
	cfg := googleConfig()
	now := time.Unix(1_800_000_000, 0)
	gone := struct{}{}
	for _, c := range []struct {
		change map[string]any
		status int
		want   string
	}{
		{map[string]any{"iss": gone}, 400, "id_token missing iss claim."},
		{map[string]any{"iss": "https://evil.example"}, 400, "id_token issuer does not match."},
		{map[string]any{"aud": gone}, 400, "id_token missing aud claim."},
		{map[string]any{"aud": nil}, 400, "id_token audience does not match."},
		{map[string]any{"aud": []any{"x", "google-client-123"}, "azp": "x"}, 400, "id_token audience does not match."},
		{map[string]any{"nonce": gone}, 400, "id_token missing nonce."},
		{map[string]any{"exp": "soon"}, 400, "id_token missing exp claim."},
		{map[string]any{"exp": now.Unix() - 30}, 400, "id_token has expired."},
		{map[string]any{"nbf": now.Unix() + 31}, 400, "id_token is not valid yet."},
		{map[string]any{"email_verified": "true"}, 403, "Google account e-mail is not verified."},
		{map[string]any{"email": "  "}, 403, "Google id_token is missing an email claim."},
		{map[string]any{"email": strings.Repeat("a", 250) + "@x.example"}, 403, "email must be at most 254 characters."},
	} {
		fields := validClaims(now)
		for k, v := range c.change {
			if v == gone {
				delete(fields, k)
			} else {
				fields[k] = v
			}
		}
		_, err := checkGoogleClaims(claims(t, fields), &cfg, "n-123", now)
		var oe *oauthError
		if !errors.As(err, &oe) || oe.status != c.status || oe.description != c.want {
			t.Errorf("%v: got %v, want %d %q", c.change, err, c.status, c.want)
		}
	}
	// An audience list with this client and no other azp is taken, as is an nbf within the skew.
	ported(t, func() {
		fields := validClaims(now)
		fields["aud"] = []any{"x", "google-client-123"}
		fields["nbf"] = now.Unix() + 30
		fields["name"] = " \u0007bad "
		id, err := checkGoogleClaims(claims(t, fields), &cfg, "n-123", now)
		if err != nil {
			t.Fatal(err)
		}
		if id.name != nil {
			t.Errorf("a name with a control character was kept: %q", *id.name)
		}
	})
}

// Rust: requested_agent_is_a_handle_or_nothing
func TestRequestedAgentIsAHandleOrNothing(t *testing.T) {
	if got, err := parseRequestedAgent(nil); got != nil || err != nil {
		t.Errorf("%v %v", got, err)
	}
	if got, err := parseRequestedAgent(strp("  ")); got != nil || err != nil {
		t.Errorf("%v %v", got, err)
	}
	ported(t, func() {
		if got, err := parseRequestedAgent(strp(" Viktor-Claude-AI ")); err != nil || deref(got) != "viktor-claude-ai" {
			t.Errorf("%v %v", deref(got), err)
		}
		for _, bad := range []string{"-x", "a_b", "a b", "x\x00y", strings.Repeat("a", 33), "<script>"} {
			_, err := parseRequestedAgent(&bad)
			var oe *oauthError
			if !errors.As(err, &oe) || oe.status != http.StatusBadRequest || oe.code != "invalid_request" {
				t.Errorf("%q: %v", bad, err)
			}
		}
	})
}

func TestRequestedScopes(t *testing.T) {
	for raw, want := range map[string][]string{
		"":                                  {"read", "write", "hooks", "channels"},
		"   ":                               {"read", "write", "hooks", "channels"},
		"read":                              {"read"},
		" myllra:write  read myller:read  ": {"write", "read"},
		"agents myllra:agents channels":     {"agents", "channels"},
	} {
		got, err := parseRequestedScopes(&raw)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %v %v, want %v", raw, got, err, want)
		}
	}
	if got, err := parseRequestedScopes(nil); err != nil || len(got) != 4 {
		t.Errorf("%v %v", got, err)
	}
	for raw, want := range map[string]string{
		`read "x"`:                  `Unknown OAuth scope "\"x\"".`,
		"read admin":                `Unknown OAuth scope "admin".`,
		"read é":                   `Unknown OAuth scope "e\u{301}".`,
		"read zw​sp":                `Unknown OAuth scope "zw\u{200b}sp".`,
		"read\x00":                  "scope must not contain NUL or control characters.",
		strings.Repeat("read ", 52): "scope must be at most 256 characters.",
	} {
		_, err := parseRequestedScopes(&raw)
		var oe *oauthError
		if !errors.As(err, &oe) || oe.code != "invalid_scope" || oe.description != want {
			t.Errorf("%.30q: %v, want %q", raw, err, want)
		}
	}
}

func TestCleanTextCountsCharactersNotBytes(t *testing.T) {
	if _, ok := checkCleanText(strings.Repeat("é", 10), 10, "f"); !ok {
		t.Error("10 characters are too many for 10")
	}
	if msg, ok := checkCleanText(strings.Repeat("é", 11), 10, "f"); ok || msg != "f must be at most 10 characters." {
		t.Errorf("%q %v", msg, ok)
	}
	if msg, ok := checkCleanText("a\u0085b", 10, "f"); ok || msg != "f must not contain NUL or control characters." {
		t.Errorf("%q %v", msg, ok)
	}
}

func TestPKCE(t *testing.T) {
	ok := strings.Repeat("aZ09-._~", 6)
	if !isValidPKCE(ok[:43]) || !isValidPKCE(strings.Repeat("a", 128)) {
		t.Error("a good verifier was refused")
	}
	for _, bad := range []string{ok[:42], strings.Repeat("a", 129), strings.Repeat("a", 42) + "+"} {
		if isValidPKCE(bad) {
			t.Errorf("%q was taken", bad)
		}
	}
	// RFC 7636, appendix B.
	if got := s256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Errorf("got %s", got)
	}
}

func TestWithoutControlsAndFirstChars(t *testing.T) {
	if got := withoutControls("a\nb\u0007c", 2); got != "ab" {
		t.Errorf("got %q", got)
	}
	if got := firstChars("åäö", 2); got != "åä" {
		t.Errorf("got %q", got)
	}
	if got := asciiLower("ÅBc-D"); got != "Åbc-d" {
		t.Errorf("got %q", got)
	}
}
