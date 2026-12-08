package oauthbroker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/tokens"
)

const (
	sessionCookie = "myllra_session"
	// legacySessionCookie is the portal's cookie before the rename, still taken so a signed-in
	// portal stays signed in.
	legacySessionCookie = "myller_session"
)

// Session is a person signed in to the portal.
type Session struct {
	PersonID     int64
	PersonHandle string
	PersonName   string
	// PersonEmail is nil for a person made without an address.
	PersonEmail *string
	// OwnChannel is the name of the person's own channel.
	OwnChannel string
	// CSRF is the token the portal's forms carry.
	CSRF string

	tokenHash []byte
}

// String names the person and hides the CSRF token.
func (s *Session) String() string {
	return fmt.Sprintf("Session { person: %q, csrf: [hidden] }", s.PersonHandle)
}

// LogValue keeps the CSRF token out of the log.
func (s *Session) LogValue() slog.Value { return slog.StringValue(s.String()) }

// LoadSession is the live session the request's cookie (myllra_session, or the legacy
// myller_session) names, of a person who was not removed; nil when there is none. It does not
// need the broker: a session outlives a server restarted with Google sign-in off.
func LoadSession(ctx context.Context, q db.Querier, h http.Header) (*Session, error) {
	token, ok := sessionToken(h)
	if !ok {
		return nil, nil
	}
	hash := tokens.Hash(token)
	var s Session
	err := q.QueryRow(ctx,
		`select s.token_hash, s.person_id, p.handle as person_handle, p.name as person_name,
                p.email as person_email, c.name as own_channel, s.csrf_token
           from web_sessions s
           join persons p on p.id = s.person_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where s.token_hash = $1
            and s.expires_at > now()
            and p.removed_at is null`,
		hash[:]).Scan(&s.tokenHash, &s.PersonID, &s.PersonHandle, &s.PersonName, &s.PersonEmail,
		&s.OwnChannel, &s.CSRF)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// CheckCSRF refuses a form that does not carry the session's CSRF token.
func (s *Session) CheckCSRF(f Form) error {
	given, _ := f.Get("csrf_token")
	if given == "" {
		return apierr.Forbidden("Missing CSRF token.")
	}
	if !equalSecret(given, s.CSRF) {
		return apierr.Forbidden("Invalid CSRF token.")
	}
	return nil
}

// End deletes the session, as signing out does.
func (s *Session) End(ctx context.Context, q db.Querier) error {
	_, err := q.Exec(ctx, "delete from web_sessions where token_hash = $1", s.tokenHash)
	return err
}

// sessionToken is the value of the first session cookie with one, in any Cookie header.
func sessionToken(h http.Header) (string, bool) {
	for _, header := range h.Values("Cookie") {
		if !isVisibleASCII(header) {
			continue
		}
		for part := range strings.SplitSeq(header, ";") {
			name, value, found := strings.Cut(strings.TrimSpace(part), "=")
			if !found {
				continue
			}
			if name = strings.TrimSpace(name); name != sessionCookie && name != legacySessionCookie {
				continue
			}
			if value = strings.TrimSpace(value); value != "" {
				return value, true
			}
		}
	}
	return "", false
}

// isVisibleASCII is what http's HeaderValue::to_str takes: tabs and the bytes from space to '~'.
func isVisibleASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != '\t' && (c < 0x20 || c > 0x7e) {
			return false
		}
	}
	return true
}

// sessionCookieHeader is the Set-Cookie value for a session token.
func sessionCookieHeader(token string, secure bool, maxAge int) string {
	cookie := fmt.Sprintf("%s=%s; HttpOnly; SameSite=Lax; Path=/; Max-Age=%d", sessionCookie, token, maxAge)
	if secure {
		cookie += "; Secure"
	}
	return cookie
}

// ClearedSessionCookie is the Set-Cookie value that signs a browser out.
func ClearedSessionCookie(secure bool) string { return sessionCookieHeader("", secure, 0) }

// startWebSession signs the person in to the portal and sends the browser there.
func (b *Broker) startWebSession(ctx context.Context, w http.ResponseWriter, personID int64) error {
	token, err := randomLabel(32)
	if err != nil {
		return err
	}
	csrf, err := randomLabel(24)
	if err != nil {
		return err
	}
	if err := insertWebSession(ctx, b.db().Pool, tokens.Hash(token), personID, csrf, b.now().Add(sessionTTL)); err != nil {
		return err
	}
	w.Header().Add("Set-Cookie", sessionCookieHeader(token, b.CookieSecure(), int(sessionTTL.Seconds())))
	redirect(w, http.StatusFound, "/portal")
	return nil
}

// StartPortalSignIn keeps a portal sign-in and returns where at Google the browser goes for it.
// Its failures are apierr's, as the portal answers.
func (b *Broker) StartPortalSignIn(ctx context.Context) (string, error) {
	if b == nil {
		return "", apierr.NotFound("Google OAuth broker is not enabled.")
	}
	labels := make([]string, 3)
	for i, n := range []int{24, 32, 24} {
		label, err := tokens.RandomLabel(n)
		if err != nil {
			b.log().Error("RNG failed", "error", err.Error())
			return "", apierr.Internal()
		}
		labels[i] = label
	}
	flowID, verifier, nonce := labels[0], labels[1], labels[2]
	if err := insertPortalFlow(ctx, b.db().Pool, flowID, verifier, nonce, b.now().Add(flowTTL)); err != nil {
		return "", err
	}
	target, err := b.googleAuthorizeURL(flowID, nonce, verifier)
	if err != nil {
		var oe *oauthError
		if errors.As(err, &oe) {
			return "", apierr.Invalid(oe.description)
		}
		return "", err
	}
	return target, nil
}
