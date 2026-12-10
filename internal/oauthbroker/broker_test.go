package oauthbroker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
)

func testBroker(t *testing.T, cfg Config) *Broker {
	t.Helper()
	b, err := New(cfg, core.New(core.Deps{}))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A nil *Broker is Google sign-in switched off: every method answers, none panics.
func TestANilBrokerIsSignInSwitchedOff(t *testing.T) {
	var b *Broker
	if b.Enabled() || b.CookieSecure() || b.AllowedDomains() != nil || b.ResourceMetadataURL() != "" {
		t.Error("a nil broker says it is on")
	}
	if m := b.ProtectedResourceMetadata(); m.Resource != "" || m.AuthorizationServers != nil {
		t.Errorf("%+v", m)
	}
	if m := b.Metadata(); m.Issuer != "" {
		t.Errorf("%+v", m)
	}
	err := b.AuthorizationServerMetadata(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != 404 || e.Message != "Google OAuth authorization server is not enabled on this server." {
		t.Errorf("got %v", err)
	}
	if _, err := b.StartPortalSignIn(context.Background()); !errors.As(err, &e) || e.Status != 404 {
		t.Errorf("got %v", err)
	}
	rec := httptest.NewRecorder()
	if err := b.answer(rec, notEnabled()); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 404 || rec.Body.String() != `{"error":"invalid_request","error_description":"Google OAuth broker is not enabled."}` {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestMetadataMatchesTheRustBuild(t *testing.T) {
	b := testBroker(t, Config{ClientID: "c", PublicURL: "https://myllra.example.com"})
	rec := httptest.NewRecorder()
	if err := b.AuthorizationServerMetadata(rec, httptest.NewRequest("GET", "/", nil)); err != nil {
		t.Fatal(err)
	}
	want := `{"issuer":"https://myllra.example.com","authorization_endpoint":"https://myllra.example.com/oauth/authorize",` +
		`"token_endpoint":"https://myllra.example.com/oauth/token","registration_endpoint":"https://myllra.example.com/oauth/register",` +
		`"cli_callback_endpoint":"https://myllra.example.com/oauth/cli-callback","response_types_supported":["code"],` +
		`"grant_types_supported":["authorization_code","refresh_token"],"code_challenge_methods_supported":["S256"],` +
		`"token_endpoint_auth_methods_supported":["none"],"scopes_supported":["read","write","hooks","channels","agents"]}`
	if rec.Code != 200 || rec.Body.String() != want {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if got := b.ResourceMetadataURL(); got != "https://myllra.example.com/.well-known/oauth-protected-resource/mcp" {
		t.Error(got)
	}
	if b.CookieSecure() != true || testBroker(t, Config{PublicURL: "http://localhost:8787"}).CookieSecure() {
		t.Error("CookieSecure")
	}
}

// Config prints as the Rust build's Debug did, with the client secret hidden.
func TestConfigHidesTheClientSecret(t *testing.T) {
	secret := "very-secret"
	cfg := Config{ClientID: "id", ClientSecret: &secret, AllowedDomains: []string{"a.example"}}
	for _, s := range []string{cfg.String(), fmt.Sprint(cfg), fmt.Sprintf("%v %+v", cfg, cfg)} {
		if strings.Contains(s, secret) || !strings.Contains(s, `client_secret: Some("[hidden]")`) {
			t.Errorf("%s", s)
		}
	}
	var log strings.Builder
	slog.New(slog.NewTextHandler(&log, nil)).Info("cfg", "cfg", cfg)
	if strings.Contains(log.String(), secret) {
		t.Errorf("logged: %s", log.String())
	}
}

func TestGoogleAuthorizeURL(t *testing.T) {
	cfg := googleConfig()
	cfg.ClientID = "id&x"
	b := testBroker(t, cfg)
	got, err := b.googleAuthorizeURL("flow", "nonce", "verifier")
	if err != nil {
		t.Fatal(err)
	}
	want := "https://accounts.google.com/o/oauth2/v2/auth?client_id=id%26x" +
		"&redirect_uri=https%3A%2F%2Fmyllra.example.com%2Foauth%2Fcallback&response_type=code" +
		"&scope=openid+email+profile&state=flow&nonce=nonce&code_challenge=" + s256("verifier") +
		"&code_challenge_method=S256&prompt=select_account&hd=sourceful.energy"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	cfg.AllowedDomains = []string{"a.example", "b.example"}
	cfg.AuthURL = "https://auth.example/o?x=1#f"
	got, _ = testBroker(t, cfg).googleAuthorizeURL("f", "n", "v")
	if !strings.HasPrefix(got, "https://auth.example/o?x=1&client_id=") || strings.Contains(got, "hd=") || !strings.Contains(got, "&prompt=select_account") || !strings.HasSuffix(got, "#f") {
		t.Errorf("got %s", got)
	}
	cfg.AuthURL = "nope"
	_, err = testBroker(t, cfg).googleAuthorizeURL("f", "n", "v")
	var oe *oauthError
	if !errors.As(err, &oe) || oe.status != 500 || oe.description != "Configured Google auth URL is invalid." {
		t.Errorf("got %v", err)
	}
}

func TestRedirectsBackToTheClient(t *testing.T) {
	got, err := codeRedirect("http://127.0.0.1:5000/cb?x=1", "myllra_oc_a", strp("s t"))
	if err != nil || got != "http://127.0.0.1:5000/cb?x=1&code=myllra_oc_a&state=s+t" {
		t.Errorf("%s %v", got, err)
	}
	got, err = codeRedirect("https://a.example/cb", "c", nil)
	if err != nil || got != "https://a.example/cb?code=c" {
		t.Errorf("%s %v", got, err)
	}
	// The error and its description lose control characters and are cut; an empty description
	// is left out.
	got, err = errorRedirect("https://a.example/cb", "access\x00_denied", strp("\n\t"), strp("st"))
	if err != nil || got != "https://a.example/cb?error=access_denied&state=st" {
		t.Errorf("%s %v", got, err)
	}
	long := strings.Repeat("é", 250)
	got, _ = errorRedirect("https://a.example/cb", strings.Repeat("e", 70), &long, nil)
	if want := "https://a.example/cb?error=" + strings.Repeat("e", 64) + "&error_description=" + strings.Repeat("%C3%A9", 200); got != want {
		t.Errorf("got %s", got)
	}
	_, err = codeRedirect("nope", "c", nil)
	var oe *oauthError
	if !errors.As(err, &oe) || oe.description != "Stored redirect_uri is invalid." {
		t.Errorf("got %v", err)
	}
}

// An OAuth failure is the RFC 6749 JSON, and anything else is classified as the REST API does.
func TestOAuthErrorShape(t *testing.T) {
	b := testBroker(t, Config{})
	for err, want := range map[error]string{
		badRequest("invalid_grant", "No."):                    `400 {"error":"invalid_grant","error_description":"No."}`,
		forbidden("access_denied", `"x"`):                     `403 {"error":"access_denied","error_description":"\"x\""}`,
		unavailable("Down."):                                  `502 {"error":"temporarily_unavailable","error_description":"Down."}`,
		fmt.Errorf("wrapped: %w", serverError("RNG failed.")): `500 {"error":"server_error","error_description":"RNG failed."}`,
		apierr.Forbidden("Not yours."):                        `403 {"error":"access_denied","error_description":"Not yours."}`,
		apierr.Unauthorized("Who?"):                           `401 {"error":"invalid_grant","error_description":"Who?"}`,
		apierr.Conflict("Taken."):                             `409 {"error":"invalid_request","error_description":"Taken."}`,
		apierr.Invalid("Form body must be UTF-8 text."):       `400 {"error":"invalid_request","error_description":"Form body must be UTF-8 text."}`,
	} {
		rec := httptest.NewRecorder()
		if b.answer(rec, err) != nil {
			t.Fatal("answer failed")
		}
		if got := fmt.Sprintf("%d %s", rec.Code, rec.Body); got != want {
			t.Errorf("%v: got %s, want %s", err, got, want)
		}
		if rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%v: %q", err, rec.Header().Get("Content-Type"))
		}
	}
	rec := httptest.NewRecorder()
	if b.answer(rec, nil) != nil || rec.Body.Len() != 0 {
		t.Error("answer wrote without an error")
	}
}

func TestRegisterChecksTheClientMetadata(t *testing.T) {
	b := testBroker(t, Config{PublicURL: "https://myllra.example.com"})
	for _, c := range []struct {
		req  registerRequest
		want string
	}{
		{registerRequest{ClientName: strp("a\x01")}, "invalid_client_metadata: client_name must not contain NUL or control characters."},
		{registerRequest{ClientName: strp(strings.Repeat("n", 101))}, "invalid_client_metadata: client_name must be at most 100 characters."},
		{registerRequest{TokenEndpointAuthMethod: strp("client_secret_basic")}, `invalid_client_metadata: Only public PKCE clients (token_endpoint_auth_method="none") are supported.`},
		{registerRequest{GrantTypes: &[]string{}}, `invalid_client_metadata: grant_types must be a subset of ["authorization_code", "refresh_token"].`},
		{registerRequest{GrantTypes: &[]string{"implicit"}}, `invalid_client_metadata: grant_types must be a subset of ["authorization_code", "refresh_token"].`},
		{registerRequest{ResponseTypes: &[]string{"token"}}, `invalid_client_metadata: response_types must be ["code"].`},
		{registerRequest{}, "invalid_redirect_uri: redirect_uris must contain 1 to 20 URIs."},
		{registerRequest{RedirectURIs: make([]string, 21)}, "invalid_redirect_uri: redirect_uris must contain 1 to 20 URIs."},
		{registerRequest{RedirectURIs: []string{"https://myllra.example.com/oauth/cli-callback", "http://evil.example/cb"}},
			"invalid_redirect_uri: HTTP redirect_uris must use a loopback host (127.0.0.1, localhost, or [::1])."},
	} {
		err := b.register(context.Background(), httptest.NewRecorder(), &c.req)
		if err == nil || err.Error() != c.want {
			t.Errorf("%+v: got %v, want %s", c.req, err, c.want)
		}
	}
}

func TestOAuthErrorStatusOfFailures(t *testing.T) {
	if notHostPerson().status != http.StatusForbidden || noSuchAgent("x").code != "access_denied" {
		t.Error("refusals")
	}
	if got := noSuchAgent("a-b").description; got != `No live agent named "a-b" belongs to you; sign in again and pick one of your own.` {
		t.Error(got)
	}
}
