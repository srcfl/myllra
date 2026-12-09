package httpapi

import (
	"fmt"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/portal"
)

// limitedSurface is the golden surface with Google sign-in on and small limits per address: two
// registrations an hour and three sign-ins a minute. Its database is never there, so a request
// that gets past its limit is refused by the broker, or answered 503 once it needs the database.
func limitedSurface(t *testing.T) *surface {
	t.Helper()
	s := testSurface(t, nil)
	b, err := oauthbroker.New(oauthbroker.Config{ClientID: "google", PublicURL: "http://myllra.test",
		AuthURL: oauthbroker.DefaultAuthURL}, s.svc)
	if err != nil {
		t.Fatal(err)
	}
	s.broker, s.portal = b, portal.New(b, s.svc)
	s.registrations = limits.PerWindow[netip.Addr](2, time.Hour)
	s.signIns = limits.PerMinute[netip.Addr](3)
	return s
}

// from is a request from the client address addr.
func from(s *surface, addr, method, target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.RemoteAddr = addr
	s.serve(w, r)
	return w
}

// expectAnswer wants status and body, and a Retry-After of retryAfter seconds, or none when it is
// 0. The clock runs on between the requests, so Retry-After may be a few seconds short; the body
// then says the same number where it has %d.
func expectAnswer(t *testing.T, what string, w *httptest.ResponseRecorder, status int, retryAfter uint64, body string) {
	t.Helper()
	header := w.Header().Get("Retry-After")
	got, err := strconv.ParseUint(header, 10, 64)
	switch {
	case retryAfter == 0 && header == "":
	case retryAfter == 0, err != nil, got > retryAfter, got+5 < retryAfter:
		t.Errorf("%s: Retry-After %q, want %d", what, header, retryAfter)
	}
	if strings.Contains(body, "%d") {
		body = fmt.Sprintf(body, got)
	}
	if w.Code != status || (body != "" && w.Body.String() != body) {
		t.Errorf("%s: %d %s; want %d %s", what, w.Code, w.Body.String(), status, body)
	}
}

// Registrations past the limit of an address are 429 in OAuth's shape, and only for that
// address; an IPv6 address counts with the rest of its /64.
func TestRegistrationsHaveALimitPerAddress(t *testing.T) {
	s := limitedSurface(t)
	const refused = `{"error":"invalid_redirect_uri","error_description":"redirect_uris must contain 1 to 20 URIs."}`
	const limited = `{"error":"temporarily_unavailable","error_description":"Too many client registrations from this address; try again in %d seconds."}`
	for i := range 2 {
		expectAnswer(t, "registration "+string(rune('1'+i)), from(s, "192.0.2.1:4000", "POST", "/oauth/register", "{}"), 400, 0, refused)
	}
	expectAnswer(t, "the third", from(s, "192.0.2.1:4001", "POST", "/oauth/register", "{}"), 429, 3600, limited)
	expectAnswer(t, "another address", from(s, "192.0.2.2:4000", "POST", "/oauth/register", "{}"), 400, 0, refused)

	expectAnswer(t, "an IPv6 address", from(s, "[2001:db8:1:2::1]:4000", "POST", "/oauth/register", "{}"), 400, 0, refused)
	expectAnswer(t, "another of its /64", from(s, "[2001:db8:1:2::2]:4000", "POST", "/oauth/register", "{}"), 400, 0, refused)
	expectAnswer(t, "a third of its /64", from(s, "[2001:db8:1:2:ffff::3]:4000", "POST", "/oauth/register", "{}"), 429, 3600, limited)
	expectAnswer(t, "another /64", from(s, "[2001:db8:1:3::1]:4000", "POST", "/oauth/register", "{}"), 400, 0, refused)
}

// /oauth/authorize and /portal/login share one limit of sign-ins per address. Past it,
// /oauth/authorize answers in OAuth's shape and the portal in its own.
func TestSignInsHaveALimitPerAddress(t *testing.T) {
	s := limitedSurface(t)
	const addr = "198.51.100.7:5000"
	expectAnswer(t, "authorize", from(s, addr, "GET", "/oauth/authorize", ""), 400, 0,
		`{"error":"invalid_request","error_description":"Missing client_id."}`)
	expectAnswer(t, "authorize again", from(s, addr, "GET", "/oauth/authorize?client_id=", ""), 400, 0, "")
	// The portal's sign-in keeps a flow, and the database is not there.
	expectAnswer(t, "the portal", from(s, addr, "GET", "/portal/login", ""), 503, 0, "")

	expectAnswer(t, "authorize past the limit", from(s, addr, "GET", "/oauth/authorize", ""), 429, 60,
		`{"error":"temporarily_unavailable","error_description":"Too many sign-ins from this address; try again in %d seconds."}`)
	expectAnswer(t, "the portal past the limit", from(s, addr, "GET", "/portal/login", ""), 429, 60,
		`{"error":{"code":"rate_limited","message":"Too many sign-ins from this address; try again in %d seconds."}}`)
	expectAnswer(t, "another address", from(s, "198.51.100.8:5000", "GET", "/portal/login", ""), 503, 0, "")
	// Registrations have a limit of their own.
	expectAnswer(t, "a registration", from(s, addr, "POST", "/oauth/register", "{}"), 400, 0, "")
}

// With Google sign-in off these routes create nothing, and nothing counts.
func TestWithSignInOffNothingCounts(t *testing.T) {
	s := limitedSurface(t)
	s.broker, s.portal = nil, portal.New(nil, s.svc)
	for range 5 {
		expectAnswer(t, "register", from(s, "192.0.2.1:4000", "POST", "/oauth/register", "{}"), 404, 0,
			`{"error":"invalid_request","error_description":"Google OAuth broker is not enabled."}`)
		expectAnswer(t, "authorize", from(s, "192.0.2.1:4000", "GET", "/oauth/authorize", ""), 404, 0, "")
		expectAnswer(t, "the portal", from(s, "192.0.2.1:4000", "GET", "/portal/login", ""), 200, 0, "")
	}
}
