package gateway

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

var b64 = base64.RawURLEncoding

const (
	sessionCookie = "__Host-myllra-session"
	flowCookie    = "__Host-myllra-flow"
	// sessionLife is how long a sign-in lasts without use. It is how long Myllra's refresh token does.
	sessionLife = 30 * 24 * time.Hour
	// flowLife is how long a person may take to sign in.
	flowLife = 10 * time.Minute
)

// session is a sign-in. It lives sealed in the browser's cookie: the gateway keeps no copy, and the
// app's JavaScript can neither read nor make one.
type session struct {
	// Access is what Myllra takes: an access token, or an agent key with no Refresh and no Expires.
	Access  string    `json:"a"`
	Refresh string    `json:"r,omitempty"`
	Expires time.Time `json:"e,omitzero"`
	// Client is the OAuth client the tokens were given to.
	Client string `json:"c,omitempty"`
	// Sealed is when the cookie was written.
	Sealed time.Time `json:"s"`
}

// flow is a sign-in under way.
type flow struct {
	State    string    `json:"s"`
	Verifier string    `json:"v"`
	Client   string    `json:"c"`
	Next     string    `json:"n,omitempty"`
	Until    time.Time `json:"u"`
}

// seals encrypt cookies. The first seals, and every one opens.
type seals struct{ all []cipher.AEAD }

func newSeals(secrets ...string) (*seals, error) {
	s := &seals{}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		key, err := hkdf.Key(sha256.New, []byte(secret), nil, "myllra-web/cookie/v1", 32)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		s.all = append(s.all, aead)
	}
	if len(s.all) == 0 {
		return nil, errors.New("no secret to seal cookies with")
	}
	return s, nil
}

// seal gives v as a cookie's value. name binds it to that cookie.
func (s *seals) seal(name string, v any) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.all[0].NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return b64.EncodeToString(s.all[0].Seal(nonce, nonce, plain, []byte(name))), nil
}

func (s *seals) open(name, value string, v any) bool {
	sealed, err := b64.DecodeString(value)
	if err != nil {
		return false
	}
	for _, aead := range s.all {
		n := aead.NonceSize()
		if len(sealed) < n {
			return false
		}
		if plain, err := aead.Open(nil, sealed[:n], sealed[n:], []byte(name)); err == nil {
			return json.Unmarshal(plain, v) == nil
		}
	}
	return false
}

func (g *Gateway) setCookie(w http.ResponseWriter, name string, v any, life time.Duration, sameSite http.SameSite) error {
	value, err := g.seals.seal(name, v)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: int(life.Seconds()), Secure: true, HttpOnly: true, SameSite: sameSite})
	return nil
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (g *Gateway) keep(w http.ResponseWriter, s session) error {
	s.Sealed = g.now()
	return g.setCookie(w, sessionCookie, s, sessionLife, http.SameSiteStrictMode)
}

// errSignedOut: there is no sign-in, or Myllra does not take it any more.
var errSignedOut = errors.New("signed out")

// session is the request's sign-in, with an access token that is still good. It renews one that is
// not, and then puts the new cookie on the answer.
func (g *Gateway) session(w http.ResponseWriter, r *http.Request) (session, error) {
	var s session
	c, err := r.Cookie(sessionCookie)
	if err != nil || !g.seals.open(sessionCookie, c.Value, &s) || s.Access == "" || g.now().Sub(s.Sealed) > sessionLife {
		return session{}, errSignedOut
	}
	if s.Refresh == "" {
		// An agent key has no end of its own: one in use stays signed in.
		if g.now().Sub(s.Sealed) > 24*time.Hour {
			return s, g.keep(w, s)
		}
		return s, nil
	}
	g.oauth.learn(s.Client)
	fresh, err := g.oauth.renewed(r.Context(), s)
	if err != nil {
		return session{}, err
	}
	if fresh.Access != s.Access {
		return fresh, g.keep(w, fresh)
	}
	return fresh, nil
}

// refuse answers a request that has no session to go on with.
func (g *Gateway) refuse(w http.ResponseWriter, err error) {
	if errors.Is(err, errSignedOut) {
		g.signedOut(w)
		return
	}
	g.cfg.Log.Warn("sign-in not renewed", "reason", err.Error())
	fail(w, http.StatusBadGateway, "unavailable", "Myllra does not answer right now.")
}

func (g *Gateway) signedOut(w http.ResponseWriter) {
	clearCookie(w, sessionCookie)
	fail(w, http.StatusUnauthorized, "signed_out", "You are signed out. Sign in again.")
}
