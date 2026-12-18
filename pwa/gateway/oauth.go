package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

const (
	// clientName is what Myllra's sign-in page calls the app.
	clientName = "Myllra web"
	// unusedClient is how long a registration that no one has signed in through is used. Myllra
	// deletes it after a day, and then shows an error the gateway never hears of.
	unusedClient = 12 * time.Hour
	// earlier is how long before its end an access token is renewed.
	earlier = time.Minute
	// keptRenewal is how long the tokens of a renewal are kept for a browser that did not get them.
	// Myllra ends a sign-in whose refresh token comes twice, and a phone often loses an answer.
	keptRenewal = 24 * time.Hour
	authTimeout = 15 * time.Second
)

// oauth signs people in through Myllra's own OAuth, as any web client does (SPEC.md).
type oauth struct {
	g *Gateway

	mu sync.Mutex
	// client is the registration in use, since when, and whether someone has signed in through it.
	client string
	since  time.Time
	used   bool
	// authorize is Myllra's sign-in page; "" when the server has no sign-in of its own.
	authorize string
	asked     time.Time
	renewals  map[[32]byte]*renewal
}

// renewal is one use of a refresh token. Requests that come together share it.
type renewal struct {
	done   chan struct{}
	result session
	err    error
	at     time.Time
}

func newOAuth(g *Gateway) *oauth { return &oauth{g: g, renewals: map[[32]byte]*renewal{}} }

// learn takes the client of a sealed session as the one to use. A gateway that starts anew finds its
// registration again that way, rather than make one more.
func (o *oauth) learn(client string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.client == "" {
		o.client, o.used = client, true
	}
}

// page is the address of Myllra's sign-in page, or "" when it has none.
func (o *oauth) page(ctx context.Context) (string, error) {
	o.mu.Lock()
	page, fresh := o.authorize, o.g.now().Sub(o.asked) < 5*time.Minute
	o.mu.Unlock()
	if fresh {
		return page, nil
	}
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.g.cfg.Upstream+"/.well-known/oauth-authorization-server", nil)
	if err != nil {
		return "", err
	}
	var meta struct {
		Authorize string `json:"authorization_endpoint"`
	}
	status, err := o.g.call(req, &meta)
	switch {
	case err != nil:
		return "", err
	case status == http.StatusNotFound:
		meta.Authorize = ""
	case status != http.StatusOK:
		return "", fmt.Errorf("the server's sign-in: HTTP %d", status)
	default:
		if u, err := url.Parse(meta.Authorize); err != nil || u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
			return "", errors.New("the server's sign-in page has no https address")
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.authorize, o.asked = meta.Authorize, o.g.now()
	return meta.Authorize, nil
}

// register gives the OAuth client to sign in with, and makes one when there is none that will last.
func (o *oauth) register(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.client != "" && (o.used || o.g.now().Sub(o.since) < unusedClient) {
		return o.client, nil
	}
	body, err := json.Marshal(map[string]any{
		"client_name":                clientName,
		"redirect_uris":              []string{o.g.callbackURL()},
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.g.cfg.Upstream+"/oauth/register", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	var made struct {
		ID string `json:"client_id"`
	}
	status, err := o.g.call(req, &made)
	if err != nil {
		return "", err
	}
	if status/100 != 2 || made.ID == "" {
		return "", fmt.Errorf("registering at the server: HTTP %d", status)
	}
	o.client, o.since, o.used = made.ID, o.g.now(), false
	return made.ID, nil
}

// trade asks for tokens. A 4xx means Myllra will never give any for this: errSignedOut.
func (o *oauth) trade(ctx context.Context, client string, form url.Values) (session, error) {
	// Once Myllra has used a refresh token up, its answer must arrive: the browser's going away does
	// not stop it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), authTimeout)
	defer cancel()
	form.Set("client_id", client)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.g.cfg.Upstream+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return session{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var got struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
	}
	status, err := o.g.call(req, &got)
	switch {
	case err != nil:
		return session{}, err
	case status == http.StatusOK && got.Access != "":
		s := session{Access: got.Access, Refresh: got.Refresh, Client: client}
		if got.Refresh != "" {
			s.Expires = o.g.now().Add(time.Duration(got.Expires) * time.Second)
		}
		return s, nil
	case status == http.StatusBadRequest || status == http.StatusUnauthorized:
		return session{}, errSignedOut
	}
	return session{}, fmt.Errorf("the server's tokens: HTTP %d", status)
}

// renewed is s with an access token that is good for a while yet.
func (o *oauth) renewed(ctx context.Context, s session) (session, error) {
	// More than one step when the browser lost several answers in a row.
	for range 8 {
		if o.g.now().Add(earlier).Before(s.Expires) {
			return s, nil
		}
		next, err := o.renew(ctx, s)
		if err != nil {
			return session{}, err
		}
		s = next
	}
	return session{}, errSignedOut
}

func (o *oauth) renew(ctx context.Context, s session) (session, error) {
	key := sha256.Sum256([]byte(s.Refresh))
	now := o.g.now()
	o.mu.Lock()
	for k, r := range o.renewals {
		if !r.at.IsZero() && now.Sub(r.at) > keptRenewal {
			delete(o.renewals, k)
		}
	}
	r, shared := o.renewals[key]
	if !shared {
		r = &renewal{done: make(chan struct{})}
		o.renewals[key] = r
	}
	o.mu.Unlock()
	if shared {
		select {
		case <-r.done:
			return r.result, r.err
		case <-ctx.Done():
			return session{}, ctx.Err()
		}
	}
	result, err := o.trade(ctx, s.Client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.Refresh}})
	o.mu.Lock()
	r.result, r.err, r.at = result, err, o.g.now()
	if err != nil && !errors.Is(err, errSignedOut) {
		delete(o.renewals, key) // the next request tries again
	}
	o.mu.Unlock()
	close(r.done)
	return result, err
}

func (g *Gateway) callbackURL() string { return g.cfg.Public + "/auth/callback" }

// signInOptions is GET /auth/options: the ways in, for the sign-in screen.
func (g *Gateway) signInOptions(w http.ResponseWriter, r *http.Request) {
	page, err := g.oauth.page(r.Context())
	if err != nil {
		g.cfg.Log.Warn("the server's sign-in is not known", "reason", err.Error())
	}
	// The sign-in page has the address people know the server at; the gateway may use another.
	server, _ := url.Parse(g.cfg.Upstream)
	portal := ""
	if u, err := url.Parse(page); err == nil && page != "" {
		server, portal = u, u.Scheme+"://"+u.Host+"/portal"
	}
	// Whether the browser has a sign-in, good or not: without one the app need not ask Myllra anything.
	_, none := r.Cookie(sessionCookie)
	writeJSON(w, http.StatusOK, map[string]any{
		"signed_in": none == nil, "oauth": page != "", "key": g.cfg.KeyLogin, "push": g.cfg.Push != nil, "server": server.Host, "portal": portal, "reachable": err == nil,
	})
}

var handle = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// login is GET /auth/login: off to Myllra's sign-in page. agent names the agent to sign in as, and
// next the view to come back to.
func (g *Gateway) login(w http.ResponseWriter, r *http.Request) {
	page, err := g.oauth.page(r.Context())
	if err == nil && page == "" {
		g.backToSignIn(w, r, "off")
		return
	}
	var client string
	if err == nil {
		client, err = g.oauth.register(r.Context())
	}
	if err != nil {
		g.cfg.Log.Warn("sign-in not started", "reason", err.Error())
		g.backToSignIn(w, r, "unavailable")
		return
	}
	f := flow{State: rand.Text(), Verifier: rand.Text() + rand.Text(), Client: client, Next: inApp(r.FormValue("next")), Until: g.now().Add(flowLife)}
	// Lax, as the browser comes back with it from another site. It holds no token.
	if err := g.setCookie(w, flowCookie, f, flowLife, http.SameSiteLaxMode); err != nil {
		g.backToSignIn(w, r, "unavailable")
		return
	}
	challenge := sha256.Sum256([]byte(f.Verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {client}, "redirect_uri": {g.callbackURL()}, "state": {f.State},
		"code_challenge": {b64.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
	}
	if agent := r.FormValue("agent"); handle.MatchString(agent) {
		q.Set("requested_agent", agent)
	}
	http.Redirect(w, r, page+"?"+q.Encode(), http.StatusSeeOther)
}

// callback is GET /auth/callback: back from Myllra with a code.
func (g *Gateway) callback(w http.ResponseWriter, r *http.Request) {
	var f flow
	c, err := r.Cookie(flowCookie)
	if err != nil || !g.seals.open(flowCookie, c.Value, &f) || g.now().After(f.Until) ||
		subtle.ConstantTimeCompare([]byte(f.State), []byte(r.FormValue("state"))) != 1 {
		g.backToSignIn(w, r, "expired")
		return
	}
	clearCookie(w, flowCookie)
	code := r.FormValue("code")
	if code == "" {
		g.backToSignIn(w, r, "denied")
		return
	}
	s, err := g.oauth.trade(r.Context(), f.Client, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {g.callbackURL()}, "code_verifier": {f.Verifier},
	})
	if err == nil {
		err = g.keep(w, s)
	}
	if err != nil {
		g.cfg.Log.Warn("sign-in not finished", "reason", err.Error())
		g.backToSignIn(w, r, "unavailable")
		return
	}
	g.oauth.mu.Lock()
	if g.oauth.client == f.Client {
		g.oauth.used = true
	}
	g.oauth.mu.Unlock()
	http.Redirect(w, r, f.Next, http.StatusSeeOther)
}

func (g *Gateway) backToSignIn(w http.ResponseWriter, r *http.Request, why string) {
	http.Redirect(w, r, "/sign-in?problem="+why, http.StatusSeeOther)
}

var view = regexp.MustCompile(`^/[A-Za-z0-9:_-]+(/[A-Za-z0-9:_-]+)*$`)

// inApp is next when it is the address of a view, and the start otherwise: the gateway sends no one
// anywhere else.
func inApp(next string) string {
	if len(next) <= 200 && view.MatchString(next) && !strings.HasPrefix(next, "/auth/") {
		return next
	}
	return "/"
}

// keyLogin is POST /auth/key: sign in with an agent's key, where the operator allows it.
func (g *Gateway) keyLogin(w http.ResponseWriter, r *http.Request) {
	if !g.cfg.KeyLogin {
		fail(w, http.StatusNotFound, "not_found", "This app takes no agent keys.")
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "invalid", "Send the key as JSON.")
		return
	}
	key := strings.TrimSpace(body.Key)
	if !api.HasPrefix(key, api.AgentKeyPrefix) || strings.ContainsFunc(key, func(c rune) bool { return c <= ' ' || c > '~' }) {
		fail(w, http.StatusBadRequest, "invalid", "An agent key starts with "+api.AgentKeyPrefix+".")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), authTimeout)
	defer cancel()
	req, err := g.upstream(ctx, http.MethodGet, "/me", nil, session{Access: key}, r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	var me struct{}
	switch status, err := g.call(req, &me); {
	case err != nil:
		g.cfg.Log.Warn("key not checked", "reason", err.Error())
		fail(w, http.StatusBadGateway, "unavailable", "Myllra does not answer right now.")
	case status == http.StatusOK:
		if err := g.keep(w, session{Access: key}); err != nil {
			fail(w, http.StatusInternalServerError, "internal", "The sign-in could not be kept.")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case status == http.StatusUnauthorized:
		fail(w, http.StatusUnauthorized, "unauthorized", "Myllra does not know this key.")
	case status == http.StatusTooManyRequests:
		fail(w, http.StatusTooManyRequests, "rate_limited", "Too many wrong keys. Wait a minute.")
	default:
		fail(w, http.StatusBadGateway, "unavailable", fmt.Sprintf("Myllra answered HTTP %d.", status))
	}
}

// logout is POST /auth/logout. It ends this device's notifications and forgets the sign-in, also when
// Myllra cannot be reached.
func (g *Gateway) logout(w http.ResponseWriter, r *http.Request) {
	if s, err := g.session(w, r); err == nil && g.cfg.Push != nil {
		ctx, cancel := context.WithTimeout(r.Context(), authTimeout)
		defer cancel()
		if err := g.removeWebhooks(ctx, s, r, r.Header.Get(api.SessionHeader)); err != nil {
			g.cfg.Log.Warn("webhook not removed at sign-out", "reason", err.Error())
		}
	}
	w.Header().Del("Set-Cookie") // a session that was renewed on the way
	clearCookie(w, sessionCookie)
	w.WriteHeader(http.StatusNoContent)
}

// call sends req and reads a JSON answer into v when it is a success. Its errors name no address with
// a query and no token.
func (g *Gateway) call(req *http.Request, v any) (int, error) {
	req.Header.Set("User-Agent", userAgent)
	resp, err := g.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode/100 == 2 && len(body) > 0 && v != nil {
		if err := json.Unmarshal(body, v); err != nil {
			return resp.StatusCode, errors.New("the server's answer is not the JSON expected")
		}
	}
	return resp.StatusCode, nil
}
