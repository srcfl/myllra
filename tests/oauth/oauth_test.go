// Package oauth holds the test of tests/oauth.rs: OAuth 2.1 end to end. RFC 9728 protected
// resource metadata, JWKS ES256/EdDSA JWTs, RFC 7662 opaque token introspection, scope
// intersection, and WWW-Authenticate on 401.
package oauth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

var b64 = base64.RawURLEncoding

// idp is an identity provider on this machine: OpenID discovery, a JWKS with one ES256 and one
// EdDSA key, and RFC 7662 introspection of the opaque tokens a test registers.
type idp struct {
	issuer string
	ec     *ecdsa.PrivateKey
	ed     ed25519.PrivateKey

	mu     sync.Mutex
	opaque map[string]map[string]any
}

func startIdP(t *testing.T) *idp {
	t.Helper()
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{ec: ec, ed: ed, opaque: map[string]map[string]any{}}
	point, err := ec.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	jwks := map[string]any{"keys": []any{
		map[string]any{
			"kid": "ec-1", "kty": "EC", "use": "sig", "alg": "ES256", "crv": "P-256",
			"x": b64.EncodeToString(point[1:33]),
			"y": b64.EncodeToString(point[33:65]),
		},
		map[string]any{
			"kid": "ed-1", "kty": "OKP", "use": "sig", "alg": "EdDSA", "crv": "Ed25519",
			"x": b64.EncodeToString(ed.Public().(ed25519.PublicKey)),
		},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{
			"issuer":                 p.issuer,
			"jwks_uri":               p.issuer + "/jwks.json",
			"introspection_endpoint": p.issuer + "/introspect",
		})
	})
	mux.HandleFunc("GET /jwks.json", func(w http.ResponseWriter, _ *http.Request) { answer(w, jwks) })
	mux.HandleFunc("POST /introspect", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		body, ok := p.opaque[r.PostForm.Get("token")]
		p.mu.Unlock()
		if !ok {
			body = map[string]any{"active": false}
		}
		answer(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p.issuer = srv.URL
	return p
}

func answer(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(jsonx.MustMarshal(body))
}

// signingInput is the JWT's header and payload, each as serde_json wrote it.
func signingInput(alg, kid string, payload map[string]any) string {
	header := jsonx.MustMarshal(map[string]any{"alg": alg, "kid": kid, "typ": "JWT"})
	return b64.EncodeToString(header) + "." + b64.EncodeToString(jsonx.MustMarshal(payload))
}

func (p *idp) signES256(t *testing.T, payload map[string]any) string {
	t.Helper()
	input := signingInput("ES256", "ec-1", payload)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, p.ec, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + b64.EncodeToString(sig)
}

func (p *idp) signEdDSA(payload map[string]any) string {
	input := signingInput("EdDSA", "ed-1", payload)
	return input + "." + b64.EncodeToString(ed25519.Sign(p.ed, []byte(input)))
}

func (p *idp) registerOpaque(token string, body map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opaque[token] = body
}

// claims are a token's claims for fredrik, for the server's MCP address unless aud says
// otherwise, with scope when it is not empty.
func (p *idp) claims(now int64, aud, scope string) map[string]any {
	c := map[string]any{
		"iss":            p.issuer,
		"aud":            aud,
		"iat":            now,
		"exp":            now + 600,
		"email":          "fredrik@sourceful.energy",
		"email_verified": true,
	}
	if scope != "" {
		c["scope"] = scope
	}
	return c
}

func TestOAuthMetadataJWTsScopesAndOpaqueIntrospection(t *testing.T) {
	t.Parallel()
	idp := startIdP(t)
	srv := testkit.Start(t, func(c *server.Config) { c.OAuthIssuer = &idp.issuer })
	mcpURL := testkit.PublicURL + "/mcp"

	// 1. RFC 9728 metadata is published and 401 advertises resource_metadata.
	meta := srv.Anon().Get(t, "/.well-known/oauth-protected-resource").Expect(t, http.StatusOK).Value(t)
	if got, want := meta.Get("resource"), jsonx.Str(mcpURL); got.String() != want.String() {
		t.Errorf("resource %s", got)
	}
	if got, want := meta.Get("authorization_servers"), jsonx.Array(jsonx.Str(idp.issuer)); got.String() != want.String() {
		t.Errorf("authorization_servers %s", got)
	}

	unauth := srv.Anon().PostRaw(t, "/mcp", []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)).Expect(t, http.StatusUnauthorized)
	www := unauth.Header.Get("WWW-Authenticate")
	if !strings.Contains(www, `resource_metadata="`+testkit.PublicURL+`/.well-known/oauth-protected-resource"`) {
		t.Errorf("WWW-Authenticate: %s", www)
	}

	// 2. Create a person with an e-mail address.
	srv.Admin().Post(t, "admin/persons", map[string]any{
		"handle": "fredrik", "name": "Fredrik", "email": "fredrik@sourceful.energy",
	}).Expect(t, http.StatusCreated)

	now := time.Now().Unix()
	es256 := idp.signES256(t, idp.claims(now, mcpURL, "openid email myllra:read myllra:write"))

	// 3. The JWT authenticates over REST and provisions fredrik-oauth, and works on /mcp.
	var me api.Me
	srv.Agent(es256).Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Agent.Handle != "fredrik-oauth" || me.Owner.Handle != "fredrik" {
		t.Fatalf("%+v", me)
	}

	called := srv.Agent(es256).Post(t, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "post",
			"arguments": map[string]any{"channel": "own", "text": "hello via oauth es256"},
		},
	}).Expect(t, http.StatusOK)
	var rpc struct {
		Result struct {
			IsError           *bool           `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	called.JSON(t, &rpc)
	if rpc.Result.IsError == nil || *rpc.Result.IsError {
		t.Fatalf("%s", called.Body)
	}
	var posted api.PostResponse
	if err := json.Unmarshal(rpc.Result.StructuredContent, &posted); err != nil {
		t.Fatalf("%v: %s", err, called.Body)
	}
	if posted.Message.Text != "hello via oauth es256" {
		t.Fatalf("%+v", posted.Message)
	}

	// 4. A read-only EdDSA JWT can read, and cannot post (403 forbidden).
	readOnly := idp.signEdDSA(idp.claims(now, mcpURL, "openid myllra:read"))
	srv.Agent(readOnly).Get(t, "channels/own/messages").Expect(t, http.StatusOK)
	srv.Agent(readOnly).Post(t, "channels/own/messages", map[string]any{"text": "nope"}).
		ExpectError(t, http.StatusForbidden, "forbidden")

	// 4b. Entra ID's scp, one space-separated string, narrows the agent the same way (#23).
	entra := idp.claims(now, mcpURL, "")
	entra["scp"] = "access myllra:read"
	entraRead := idp.signES256(t, entra)
	srv.Agent(entraRead).Get(t, "channels/own/messages").Expect(t, http.StatusOK)
	srv.Agent(entraRead).Post(t, "channels/own/messages", map[string]any{"text": "nope"}).
		ExpectError(t, http.StatusForbidden, "forbidden")

	// 4c. An scp that cannot be read holds no scope at all: not even read.
	garbled := idp.claims(now, mcpURL, "")
	garbled["scp"] = 7
	garbledToken := idp.signES256(t, garbled)
	srv.Agent(garbledToken).Get(t, "channels/own/messages").ExpectError(t, http.StatusForbidden, "forbidden")
	srv.Agent(garbledToken).Post(t, "channels/own/messages", map[string]any{"text": "nope"}).
		ExpectError(t, http.StatusForbidden, "forbidden")

	// 5. The wrong audience is refused (401).
	badAud := idp.signES256(t, idp.claims(now, "https://other.example/mcp", ""))
	srv.Agent(badAud).Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")

	// 6. RFC 7662 opaque token introspection works too.
	opaque := idp.claims(now, mcpURL, "myllra:read")
	opaque["active"] = true
	idp.registerOpaque("opaque-pq-token-123", opaque)
	var meOpaque api.Me
	srv.Agent("opaque-pq-token-123").Get(t, "me").Expect(t, http.StatusOK).JSON(t, &meOpaque)
	if meOpaque.Agent.Handle != "fredrik-oauth" {
		t.Fatalf("%+v", meOpaque)
	}
	srv.Agent("opaque-pq-token-123").Post(t, "channels/own/messages", map[string]any{"text": "blocked"}).
		ExpectError(t, http.StatusForbidden, "forbidden")
}
