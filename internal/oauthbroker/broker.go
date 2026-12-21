package oauthbroker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/jose"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/tokens"
)

const (
	DefaultIssuerURL = "https://accounts.google.com"
	DefaultAuthURL   = "https://accounts.google.com/o/oauth2/v2/auth"
	DefaultTokenURL  = "https://oauth2.googleapis.com/token"
	DefaultJWKSURL   = "https://www.googleapis.com/oauth2/v3/certs"
)

const (
	clientPrefix  = "myllra_cl_"
	codePrefix    = "myllra_oc_"
	accessPrefix  = "myllra_oa_"
	refreshPrefix = "myllra_or_"

	clockSkew = 30 * time.Second
	flowTTL   = 10 * time.Minute
	codeTTL   = 5 * time.Minute
	// choiceTTL is how long the page where a person picks an agent stays good.
	choiceTTLMinutes = 10
	choiceTTL        = choiceTTLMinutes * time.Minute
	accessTTLSeconds = 3600
	accessTTL        = accessTTLSeconds * time.Second
	refreshTTL       = 30 * 24 * time.Hour
	sessionTTL       = 12 * time.Hour
)

// How a sign-in came to its agent, in the oauth.agent_choice audit entry.
const (
	viaRequested = "requested_agent"
	viaPicker    = "picker"
	viaCreated   = "created"
	viaDefault   = "default"
)

// Config is the broker's settings (MYLLRA_GOOGLE_*). ClientSecret prints as [hidden].
type Config struct {
	ManagedClientID    string
	ManagedRedirectURI string
	ClientID           string
	ClientSecret       *string
	AllowedDomains     []string
	AutoProvision      bool
	IssuerURL          string
	AuthURL            string
	TokenURL           string
	JWKSURL            string
	PublicURL          string
}

// String shows the settings with the client secret hidden.
func (c Config) String() string {
	secret := "None"
	if c.ClientSecret != nil {
		secret = `Some("[hidden]")`
	}
	return fmt.Sprintf("GoogleOAuthConfig { client_id: %q, client_secret: %s, allowed_domains: %q, "+
		"auto_provision: %t, issuer_url: %q, auth_url: %q, token_url: %q, jwks_url: %q, public_url: %q }",
		c.ClientID, secret, c.AllowedDomains, c.AutoProvision, c.IssuerURL, c.AuthURL, c.TokenURL,
		c.JWKSURL, c.PublicURL)
}

// LogValue keeps the client secret out of the log.
func (c Config) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Broker is the authorization server. A nil *Broker is the broker switched off: every method
// answers as the Rust build does without Google sign-in.
type Broker struct {
	cfg  Config
	svc  *core.Service
	http *http.Client
	keys *jose.Cache
}

// New makes a Broker. Its HTTP client, for Google's token endpoint and key set, is
// jose.NewClient, as the Rust build made the same client for both: it gives up after 10 seconds
// (5 to connect), says it is myllra/<version> and trusts Mozilla's roots alone.
func New(cfg Config, svc *core.Service) (*Broker, error) {
	if err := CheckManagedClient(cfg.ManagedClientID, cfg.ManagedRedirectURI); err != nil {
		return nil, err
	}
	client := jose.NewClient()
	return &Broker{
		cfg:  cfg,
		svc:  svc,
		http: client,
		keys: &jose.Cache{URL: cfg.JWKSURL, Client: client},
	}, nil
}

// Enabled reports whether Google sign-in is on.
func (b *Broker) Enabled() bool { return b != nil }

// CookieSecure reports whether cookies carry Secure (an https public URL).
func (b *Broker) CookieSecure() bool {
	return b != nil && strings.HasPrefix(b.cfg.PublicURL, "https://")
}

// AllowedDomains are the Google Workspace domains that may sign in; empty is any.
func (b *Broker) AllowedDomains() []string {
	if b == nil {
		return nil
	}
	return b.cfg.AllowedDomains
}

// ProtectedResourceMetadata is /.well-known/oauth-protected-resource with the broker on.
func (b *Broker) ProtectedResourceMetadata() extoauth.ProtectedResourceMetadata {
	if b == nil {
		return extoauth.ProtectedResourceMetadata{}
	}
	return extoauth.ProtectedResourceMetadata{
		Resource:               b.cfg.PublicURL + "/mcp",
		AuthorizationServers:   []string{b.cfg.PublicURL},
		ScopesSupported:        knownScopes(),
		BearerMethodsSupported: []string{"header"},
	}
}

// ResourceMetadataURL is the address of ProtectedResourceMetadata, for WWW-Authenticate; empty
// with the broker off.
func (b *Broker) ResourceMetadataURL() string {
	if b == nil {
		return ""
	}
	return strings.TrimRight(b.cfg.PublicURL, "/") + "/.well-known/oauth-protected-resource/mcp"
}

func knownScopes() []string { return append([]string(nil), core.KnownScopes...) }

func (b *Broker) db() *db.DB { return b.svc.DB }

func (b *Broker) log() *slog.Logger {
	if b == nil || b.svc == nil || b.svc.Log == nil {
		return slog.Default()
	}
	return b.svc.Log
}

func (b *Broker) now() time.Time {
	if b.svc != nil && b.svc.Now != nil {
		return b.svc.Now()
	}
	return time.Now()
}

// cliCallbackURL is this server's copy-code page for myllra login --oauth --no-browser.
func (b *Broker) cliCallbackURL() string { return b.cfg.PublicURL + "/oauth/cli-callback" }

func (b *Broker) googleCallbackURL() string { return b.cfg.PublicURL + "/oauth/callback" }

// randomLabel is tokens.RandomLabel with the broker's failure.
func randomLabel(n int) (string, error) {
	s, err := tokens.RandomLabel(n)
	if err != nil {
		return "", rngFailed()
	}
	return s, nil
}

// ---- Google ----

// googleAuthorizeURL is where a sign-in goes at Google. It asks Google to let the person pick an
// account (prompt=select_account): without it, a browser already signed in to another Google
// account, such as a private one, went back with that account at once, and the server refused its
// domain with no way to choose the work account.
func (b *Broker) googleAuthorizeURL(flowID, nonce, verifier string) (string, error) {
	u, ok := parseWebURL(b.cfg.AuthURL)
	if !ok {
		return "", serverError("Configured Google auth URL is invalid.")
	}
	pairs := [][2]string{
		{"client_id", b.cfg.ClientID},
		{"redirect_uri", b.googleCallbackURL()},
		{"response_type", "code"},
		{"scope", "openid email profile"},
		{"state", flowID},
		{"nonce", nonce},
		{"code_challenge", s256(verifier)},
		{"code_challenge_method", "S256"},
		{"prompt", "select_account"},
	}
	if len(b.cfg.AllowedDomains) == 1 {
		pairs = append(pairs, [2]string{"hd", b.cfg.AllowedDomains[0]})
	}
	u.appendPairs(pairs...)
	return u.String(), nil
}

// exchangeGoogleCode trades Google's code for its id_token.
func (b *Broker) exchangeGoogleCode(ctx context.Context, code, verifier string) (string, error) {
	fields := [][2]string{
		{"grant_type", "authorization_code"},
		{"code", code},
		{"client_id", b.cfg.ClientID},
		{"redirect_uri", b.googleCallbackURL()},
		{"code_verifier", verifier},
	}
	if b.cfg.ClientSecret != nil {
		fields = append(fields, [2]string{"client_secret", *b.cfg.ClientSecret})
	}
	unreachable := unavailable("Could not reach the Google token endpoint.")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.cfg.TokenURL, strings.NewReader(jsonx.EncodeForm(fields)))
	if err != nil {
		b.log().Warn("Google token exchange request failed", "error", err.Error())
		return "", unreachable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := b.http.Do(req)
	if err != nil {
		b.log().Warn("Google token exchange request failed", "error", err.Error())
		return "", unreachable
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", badRequest("invalid_grant", "Google rejected the authorization code.")
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", unavailable("Google token endpoint returned invalid JSON.")
	}
	var answer struct {
		IDToken *string `json:"id_token"`
	}
	if err := jsonx.DecodeStrict(raw, &answer, jsonx.DecodeOptions{}); err != nil {
		return "", unavailable("Google token endpoint returned invalid JSON.")
	}
	if answer.IDToken == nil || *answer.IDToken == "" {
		return "", badRequest("invalid_grant", "Google token response lacked an id_token.")
	}
	return *answer.IDToken, nil
}

// googleIdentity is the person Google vouched for.
type googleIdentity struct {
	email string
	// name is Google's, trimmed, when it has one without control characters.
	name *string
}

// verifyIDToken checks the id_token's signature against Google's keys, fetched again once when
// none verifies it (at most once per jose.RefetchInterval), and then its claims.
func (b *Broker) verifyIDToken(ctx context.Context, idToken, nonce string) (*googleIdentity, error) {
	keys, err := b.keys.Keys(ctx, "")
	if err != nil {
		return nil, b.jwksFailure(err)
	}
	payload, err := jose.Verify(idToken, keys)
	if err != nil {
		if !jose.IsSignatureMiss(err) {
			var invalid *jose.VerifyError
			if errors.As(err, &invalid) {
				return nil, &oauthError{status: http.StatusUnauthorized, code: "invalid_grant", description: invalid.Reason}
			}
			return nil, err
		}
		fresh, err := b.keys.Refresh(ctx)
		if err != nil {
			return nil, b.jwksFailure(err)
		}
		if payload, err = jose.Verify(idToken, fresh); err != nil {
			return nil, badRequest("invalid_grant", "Google id_token signature could not be verified.")
		}
	}
	return checkGoogleClaims(payload, &b.cfg, nonce, b.now())
}

func (b *Broker) jwksFailure(err error) error {
	switch jose.FetchFailureOf(err) {
	case jose.FetchUnreachable:
		b.log().Warn("failed to fetch Google OAuth JWKS", "error", err.Error())
		return unavailable("Could not reach the Google JWKS endpoint.")
	case jose.FetchStatus:
		return unavailable("Google JWKS endpoint returned an error.")
	case jose.FetchJSON:
		b.log().Warn("invalid Google JWKS JSON", "error", err.Error())
		return unavailable("Google JWKS endpoint returned invalid JSON.")
	}
	return err
}

// ---- /oauth/authorize ----

type authorizeQuery struct {
	ResponseType        *string `json:"response_type"`
	ClientID            *string `json:"client_id"`
	RedirectURI         *string `json:"redirect_uri"`
	CodeChallenge       *string `json:"code_challenge"`
	CodeChallengeMethod *string `json:"code_challenge_method"`
	State               *string `json:"state"`
	Scope               *string `json:"scope"`
	Resource            *string `json:"resource"`
	// RequestedAgent is the handle of one of the signing-in person's own agents that the client
	// wants to act as. A code goes straight to the CLI (a loopback redirect_uri); any other
	// client, the copy-code page /oauth/cli-callback included, gets it only once the person has
	// confirmed it on a page after Google, since anyone may register a client. Without it, a
	// person with more than one agent picks one on that page.
	RequestedAgent *string `json:"requested_agent"`
}

// Authorize is GET /oauth/authorize: it keeps what the client asked for and sends the browser to
// Google.
func (b *Broker) Authorize(w http.ResponseWriter, r *http.Request) error {
	var q authorizeQuery
	if err := httpx.ReadQuery(r, &q); err != nil {
		return err
	}
	if b == nil {
		return b.answer(w, notEnabled())
	}
	return b.answer(w, b.authorize(r.Context(), w, &q))
}

func (b *Broker) authorize(ctx context.Context, w http.ResponseWriter, q *authorizeQuery) error {
	clientID := strings.TrimSpace(deref(q.ClientID))
	if clientID == "" {
		return badRequest("invalid_request", "Missing client_id.")
	}
	if err := cleanText(clientID, 128, "client_id", "invalid_request"); err != nil {
		return err
	}
	redirectURI := deref(q.RedirectURI)
	if redirectURI == "" {
		return badRequest("invalid_request", "Missing redirect_uri.")
	}
	if err := cleanText(redirectURI, 2048, "redirect_uri", "invalid_request"); err != nil {
		return err
	}
	registered, found, err := b.authorizeClient(ctx, clientID, redirectURI)
	if err != nil {
		return err
	}
	if !found {
		return badRequest("invalid_client", "Unknown client_id.")
	}
	if !containsString(registered, redirectURI) {
		return badRequest("invalid_redirect_uri", "redirect_uri does not match any registered URI for this client.")
	}
	if deref(q.ResponseType) != "code" {
		return badRequest("unsupported_response_type", `response_type must be "code".`)
	}
	if q.CodeChallengeMethod == nil || *q.CodeChallengeMethod != "S256" {
		return badRequest("invalid_request", `code_challenge_method must be "S256".`)
	}
	challenge := deref(q.CodeChallenge)
	if challenge == "" {
		return badRequest("invalid_request", "Missing code_challenge.")
	}
	if !isValidPKCE(challenge) {
		return badRequest("invalid_request", "Malformed code_challenge.")
	}
	var clientState *string
	if q.State != nil && *q.State != "" {
		if err := cleanText(*q.State, 512, "state", "invalid_request"); err != nil {
			return err
		}
		clientState = q.State
	}
	var resource *string
	if res := strings.TrimSpace(deref(q.Resource)); res != "" {
		if err := cleanText(res, 2048, "resource", "invalid_target"); err != nil {
			return err
		}
		if err := validateResource(res, b.cfg.PublicURL); err != nil {
			return err
		}
		resource = &res
	}
	requested, err := parseRequestedAgent(q.RequestedAgent)
	if err != nil {
		return err
	}
	scopes, err := parseRequestedScopes(q.Scope)
	if err != nil {
		return err
	}
	flowID, err := randomLabel(24)
	if err != nil {
		return err
	}
	verifier, err := randomLabel(32)
	if err != nil {
		return err
	}
	nonce, err := randomLabel(24)
	if err != nil {
		return err
	}
	scopesJSON, err := jsonbOf(scopes)
	if err != nil {
		return err
	}
	g := grant{
		clientID:      clientID,
		redirectURI:   redirectURI,
		clientState:   clientState,
		codeChallenge: challenge,
		resource:      resource,
		scopes:        scopesJSON,
	}
	if err := insertOAuthFlow(ctx, b.db().Pool, flowID, g, verifier, nonce, b.now().Add(flowTTL), requested); err != nil {
		return err
	}
	target, err := b.googleAuthorizeURL(flowID, nonce, verifier)
	if err != nil {
		return err
	}
	redirect(w, http.StatusFound, target)
	return nil
}

// ---- /oauth/callback ----

type callbackQuery struct {
	Code             *string `json:"code"`
	State            *string `json:"state"`
	Error            *string `json:"error"`
	ErrorDescription *string `json:"error_description"`
}

// Callback is GET /oauth/callback, where Google sends the browser back: it signs the person in,
// and gives the client its code, or the portal its session, or the page to pick an agent on.
func (b *Broker) Callback(w http.ResponseWriter, r *http.Request) error {
	var q callbackQuery
	if err := httpx.ReadQuery(r, &q); err != nil {
		return err
	}
	if b == nil {
		return b.answer(w, notEnabled())
	}
	return b.answer(w, b.callback(r.Context(), w, &q))
}

func (b *Broker) callback(ctx context.Context, w http.ResponseWriter, q *callbackQuery) error {
	flowID := deref(q.State)
	if flowID == "" {
		return badRequest("invalid_request", "Missing state parameter.")
	}
	if err := cleanText(flowID, 256, "state", "invalid_request"); err != nil {
		return err
	}
	f, err := takeFlow(ctx, b.db().Pool, flowID)
	if err != nil {
		return err
	}
	if f == nil {
		return badRequest("invalid_request", "Unknown or already used authorization state.")
	}
	if !f.expiresAt.After(b.now()) {
		return badRequest("invalid_request", "Authorization flow has expired; start again.")
	}

	if errCode := deref(q.Error); errCode != "" {
		if f.kind == "oauth" && f.redirectURI != nil {
			target, err := errorRedirect(*f.redirectURI, errCode, q.ErrorDescription, f.clientState)
			if err != nil {
				return err
			}
			redirect(w, http.StatusFound, target)
			return nil
		}
		return writeErrorPage(w, http.StatusBadRequest, "Sign-in cancelled", "Google Workspace sign-in was cancelled or denied.")
	}

	code := deref(q.Code)
	if code == "" {
		return badRequest("invalid_request", "Missing authorization code.")
	}
	if err := cleanText(code, 2048, "code", "invalid_request"); err != nil {
		return err
	}
	idToken, err := b.exchangeGoogleCode(ctx, code, f.googleVerifier)
	if err != nil {
		return err
	}
	identity, err := b.verifyIDToken(ctx, idToken, f.nonce)
	if err != nil {
		return err
	}

	// A code that leaves the person's machine waits for them to confirm it on the page.
	confirm := !(f.redirectURI != nil && isCLIRedirect(*f.redirectURI))
	var wanted want
	switch {
	case f.kind == "oauth" && f.requestedAgent != nil:
		wanted = want{named: *f.requestedAgent, confirm: confirm}
	case f.kind == "oauth":
		wanted = want{any: true, confirm: confirm}
	}
	in, err := b.signIn(ctx, identity, wanted)
	if err != nil {
		// A named agent that may not be had: the client hears it at once, as the OAuth error of
		// RFC 6749 §4.1.2.1, so the CLI stops waiting instead of running out its time.
		var oe *oauthError
		if errors.As(err, &oe) && oe.toClient {
			if f.redirectURI == nil {
				return serverError("OAuth flow missing redirect_uri.")
			}
			target, err := errorRedirect(*f.redirectURI, oe.code, &oe.description, f.clientState)
			if err != nil {
				return err
			}
			redirect(w, http.StatusFound, target)
			return nil
		}
		return err
	}

	if f.kind == "portal" {
		return b.startWebSession(ctx, w, in.personID)
	}

	// flow_kind == "oauth"
	if f.clientID == nil {
		return serverError("OAuth flow missing client_id.")
	}
	if f.redirectURI == nil {
		return serverError("OAuth flow missing redirect_uri.")
	}
	if f.codeChallenge == nil {
		return serverError("OAuth flow missing code_challenge.")
	}
	g := &grant{
		clientID:      *f.clientID,
		redirectURI:   *f.redirectURI,
		clientState:   f.clientState,
		codeChallenge: *f.codeChallenge,
		resource:      f.resource,
		scopes:        f.scopes,
	}
	switch {
	case in.agent != nil:
		return b.finishGrant(ctx, w, g, in.actor(), in.personID, *in.agent, in.via, http.StatusFound)
	case in.pick != nil:
		return b.offerChoice(ctx, w, g, in, in.pick)
	}
	return serverError("OAuth flow missing resolved agent.")
}

// finishGrant issues the client its one-time code for agent, writes down which agent it got and
// how (oauth.agent_choice), and sends the browser back to the client.
func (b *Broker) finishGrant(ctx context.Context, w http.ResponseWriter, g *grant, actor core.Actor, personID int64, agent agentRef, via string, status int) error {
	return b.issueCode(ctx, w, g, actor, personID, via, status, func(pgx.Tx) (agentRef, error) { return agent, nil })
}

// issueCode is finishGrant for an agent that is settled inside the transaction that writes the
// code: agentFor runs first, and an agent it makes is made only when the code is, so a failure
// leaves neither behind.
func (b *Broker) issueCode(ctx context.Context, w http.ResponseWriter, g *grant, actor core.Actor, personID int64, via string, status int, agentFor func(tx pgx.Tx) (agentRef, error)) error {
	suffix, err := randomLabel(32)
	if err != nil {
		return err
	}
	code := codePrefix + suffix
	err = b.db().InTx(ctx, func(tx pgx.Tx) error {
		agent, err := agentFor(tx)
		if err != nil {
			return err
		}
		if err := insertCode(ctx, tx, tokens.Hash(code), g, personID, agent.id, b.now().Add(codeTTL)); err != nil {
			return err
		}
		return core.WriteAudit(ctx, tx, actor, "oauth.agent_choice", agent.handle,
			map[string]any{"client_id": g.clientID, "via": via})
	})
	if err != nil {
		return err
	}
	target, err := codeRedirect(g.redirectURI, code, g.clientState)
	if err != nil {
		return err
	}
	redirect(w, status, target)
	return nil
}

// offerChoice keeps what the client asked for under a new one-time id, and shows the person
// their agents to pick from, the named one picked to begin with when the client named one. The
// id and a CSRF token go in the page's form; Choose takes them back. What guards the form is the
// id: it is secret (32 random bytes, kept here only as its SHA-256) and spent by the first try.
// The CSRF token sits on the same page, so it adds a second check rather than more protection.
func (b *Broker) offerChoice(ctx context.Context, w http.ResponseWriter, g *grant, in *signedIn, p *pick) error {
	return b.showChoice(ctx, w, g, in.personID, in.personHandle, in.personName, p.agents, p.named,
		b.now().Add(choiceTTL), nil)
}

// showChoice keeps g under a new one-time id that runs out at expires, and shows the picker.
// again is what the person typed into the "new agent" fields when the page is shown a second
// time, because that was refused; nil on the first.
func (b *Broker) showChoice(ctx context.Context, w http.ResponseWriter, g *grant, personID int64, personHandle, personName string, agents []choiceAgent, named *string, expires time.Time, again *newAgentAgain) error {
	id, err := randomLabel(32)
	if err != nil {
		return err
	}
	csrf, err := randomLabel(24)
	if err != nil {
		return err
	}
	var name string
	var fresh newAgentFields
	err = b.db().InTx(ctx, func(tx pgx.Tx) error {
		if err := insertChoice(ctx, tx, tokens.Hash(id), csrf, g, personID, expires); err != nil {
			return err
		}
		name, err = clientName(ctx, tx, g.clientID)
		if err != nil {
			return err
		}
		if again == nil {
			fresh, err = suggestNewAgent(ctx, tx, personHandle, name)
		}
		return err
	})
	if err != nil {
		return err
	}
	page := &choicePage{
		PersonHandle: personHandle,
		PersonName:   personName,
		ClientName:   name,
		RedirectURI:  g.redirectURI,
		Choice:       id,
		CSRFToken:    csrf,
		Agents:       b.withOtherClients(ctx, agents, name),
		Named:        named,
		NewAgent:     fresh,
		Minutes:      minutesLeft(expires.Sub(b.now())),
	}
	if again != nil {
		page.NewAgent = again.fields
		page.NewSelected = true
		page.NewError = again.err.Message
		page.Status = again.err.Status
	}
	return writeChoicePage(w, page)
}

// withOtherClients is agents, each with the clients other than the app called appName that used
// it in the last day (SPEC.md, "Shared agents"), so the person sees which agents another app
// already uses and can pick another. The page is shown without them when they cannot be found.
func (b *Broker) withOtherClients(ctx context.Context, agents []choiceAgent, appName string) []choiceAgent {
	ids := make([]int64, len(agents))
	for i, a := range agents {
		ids[i] = a.id
	}
	clients, err := core.AgentClients(ctx, b.db().Pool, ids)
	if err != nil {
		if ctx.Err() == nil {
			b.log().Warn("could not find which clients use the agents on a choice page", "error", err.Error())
		}
		return agents
	}
	self, isClient := core.AppClient(appName)
	out := slices.Clone(agents)
	for i, a := range out {
		var others []string
		for _, c := range clients[a.id] {
			if !isClient || c.Key != self.Key {
				others = append(others, c.Name)
			}
		}
		out[i].AlsoUsedBy = inWords(others)
	}
	return out
}

// inWords is a list of names as a sentence has it: "A", "A and B", "A, B and C"; "" for none.
func inWords(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// ---- /oauth/choose ----

// Choose is POST /oauth/choose: the agent the person picked on the page the callback showed. The
// form carries the page's one-time choice id, its csrf_token, and the agent. The id is spent by
// the first try, whatever comes of it; knowing it is what lets a post through (see offerChoice).
// Only a live agent of the signed-in person that has not run out may be picked; any other
// handle, another person's or none at all, is refused with the same words, and never swapped for
// another agent. Everything is checked again here, since the person or the agent may have been
// removed, or run out, while the page was open.
func (b *Broker) Choose(w http.ResponseWriter, r *http.Request) error {
	body, err := httpx.ReadBody(r)
	if err != nil {
		return err
	}
	if b == nil {
		return b.answer(w, notEnabled())
	}
	return b.answer(w, b.choose(r.Context(), w, body))
}

func (b *Broker) choose(ctx context.Context, w http.ResponseWriter, body []byte) error {
	form, err := ParseForm(body)
	if err != nil {
		return err
	}
	id, _ := form.Get("choice")
	if id == "" {
		return badRequest("invalid_request", "Missing choice.")
	}
	if err := cleanText(id, 128, "choice", "invalid_request"); err != nil {
		return err
	}
	c, err := takeChoice(ctx, b.db().Pool, tokens.Hash(id))
	if err != nil {
		return err
	}
	if c == nil {
		return badRequest("invalid_request", "Unknown or already used agent choice; sign in again.")
	}
	if !c.expiresAt.After(b.now()) {
		return badRequest("invalid_request", "The agent choice has expired; sign in again.")
	}
	if given, ok := form.Get("csrf_token"); !ok || !equalSecret(given, c.csrfToken) {
		return forbidden("access_denied", "Invalid CSRF token; sign in again.")
	}
	picked, _ := form.Get("agent")
	picked = asciiLower(strings.TrimSpace(picked))
	if picked == "" {
		return badRequest("invalid_request", "No agent was picked; sign in again.")
	}
	if err := cleanText(picked, 64, "agent", "invalid_request"); err != nil {
		return err
	}

	p, err := personByID(ctx, b.db().Pool, c.personID)
	if err != nil {
		return err
	}
	switch {
	case p != nil && !p.removed && p.partnerOrgID == nil:
	case p != nil && !p.removed:
		return notHostPerson()
	default:
		return forbidden("access_denied", "This person account has been removed.")
	}
	if picked == newAgentChoice {
		return b.chooseNew(ctx, w, c, p, form)
	}
	agent, err := ownedLiveAgent(ctx, b.db().Pool, c.personID, picked)
	if err != nil {
		return err
	}
	if agent == nil {
		return noSuchAgent(picked)
	}
	return b.finishGrant(ctx, w, &c.grant, core.PersonActor(p.handle, p.name), c.personID, *agent, viaPicker, http.StatusSeeOther)
}

// ---- redirects ----

// redirect answers with status and Location, and no body.
func redirect(w http.ResponseWriter, status int, target string) {
	w.Header().Set("Location", target)
	w.WriteHeader(status)
}

// codeRedirect is the client's redirect_uri with the code and its state.
func codeRedirect(redirectURI, code string, state *string) (string, error) {
	u, ok := parseWebURL(redirectURI)
	if !ok {
		return "", serverError("Stored redirect_uri is invalid.")
	}
	pairs := [][2]string{{"code", code}}
	if state != nil {
		pairs = append(pairs, [2]string{"state", *state})
	}
	u.appendPairs(pairs...)
	return u.String(), nil
}

// errorRedirect is the client's redirect_uri with an OAuth error, its description (without
// control characters, at most 200 of them) and the client's state.
func errorRedirect(redirectURI, code string, description, state *string) (string, error) {
	u, ok := parseWebURL(redirectURI)
	if !ok {
		return "", serverError("Stored redirect_uri is invalid.")
	}
	pairs := [][2]string{{"error", withoutControls(code, 64)}}
	if description != nil {
		if desc := withoutControls(*description, 200); desc != "" {
			pairs = append(pairs, [2]string{"error_description", desc})
		}
	}
	if state != nil {
		pairs = append(pairs, [2]string{"state", *state})
	}
	u.appendPairs(pairs...)
	return u.String(), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}
