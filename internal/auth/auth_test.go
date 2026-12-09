package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
)

func headers(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(pairs); i += 2 {
		h.Add(pairs[i], pairs[i+1])
	}
	return h
}

// limiter lets allow failures through per address, then refuses with 42 seconds to wait.
type limiter struct {
	allow int
	hits  map[netip.Addr]int
}

func (l *limiter) Hit(ip netip.Addr) (uint64, bool) {
	if l.hits == nil {
		l.hits = map[netip.Addr]int{}
	}
	l.hits[ip]++
	if l.hits[ip] > l.allow {
		return 42, false
	}
	return 0, true
}

func testAuthenticator(cfg Config, allow int) (*Authenticator, *limiter, *core.Service) {
	svc := core.New(core.Deps{Log: slog.New(slog.DiscardHandler)})
	l := &limiter{allow: allow}
	return newAuthenticator(svc, cfg, l), l, svc
}

func apiError(t *testing.T, err error) *apierr.Error {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("not an API error: %v", err)
	}
	return e
}

func expectError(t *testing.T, err error, status int, code, message string) {
	t.Helper()
	e := apiError(t, err)
	if e.Status != status || e.Code != code || (message != "" && e.Message != message) {
		t.Errorf("got %d %s %q, want %d %s %q", e.Status, e.Code, e.Message, status, code, message)
	}
}

// auth::tests::bearer_reads_the_token
func TestBearerReadsTheToken(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
		ok    bool
	}{
		{"Bearer abc", "abc", true},
		{"bearer abc", "abc", true},
		{"BEARER abc", "abc", true},
		{"Basic abc", "", false},
		{"Bearer ", "", false},
		{"Bearer", "", false},
		// The first space splits; the rest is trimmed.
		{"Bearer   abc  ", "abc", true},
		{"Bearer\tabc", "", false},
		{"Bearer a b", "a b", true},
		// What HeaderValue::to_str refuses: anything but visible ASCII and tabs.
		{"Bearer kupé", "", false},
		{"Bearer a\x01b", "", false},
		{"Bearer a\tb", "a\tb", true},
	} {
		got, ok := Bearer(headers("Authorization", tc.value))
		if got != tc.want || ok != tc.ok {
			t.Errorf("Bearer(%q) = %q %v, want %q %v", tc.value, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := Bearer(http.Header{}); ok {
		t.Error("a token without the header")
	}
	// Only the first Authorization counts, as HeaderMap::get.
	if got, _ := Bearer(headers("Authorization", "Basic x", "Authorization", "Bearer y")); got != "" {
		t.Errorf("read the second header: %q", got)
	}
}

// auth::tests::session_header_rules
func TestSessionHeaderRules(t *testing.T) {
	session := func(h http.Header) string {
		t.Helper()
		s, err := SessionFromHeaders(h)
		if err != nil {
			t.Fatalf("%v: %v", h, err)
		}
		return s
	}
	if got := session(http.Header{}); got != "default" {
		t.Errorf("none: %q", got)
	}
	if got := session(headers("Myllra-Session", "mac/myllra")); got != "mac/myllra" {
		t.Errorf("set: %q", got)
	}
	if got := session(headers("Myllra-Session", "")); got != "default" {
		t.Errorf("empty: %q", got)
	}
	// The command line sends a folder name as raw UTF-8.
	if got := session(headers("Myllra-Session", "mac/kupé")); got != "mac/kupé" {
		t.Errorf("UTF-8: %q", got)
	}
	_, err := SessionFromHeaders(headers("Myllra-Session", "tab\there"))
	expectError(t, err, http.StatusBadRequest, "invalid", "")
}

func TestASessionHeaderThatIsNotUTF8Is400(t *testing.T) {
	_, err := SessionFromHeaders(headers("Myllra-Session", "\xffA"))
	expectError(t, err, http.StatusBadRequest, "invalid", "The Myllra-Session header must be UTF-8 text.")
	// The legacy name is read the same way.
	_, err = SessionFromHeaders(headers("Myller-Session", "\xffA"))
	expectError(t, err, http.StatusBadRequest, "invalid", "The Myllra-Session header must be UTF-8 text.")
}

// auth::tests::the_session_header_from_before_the_rename_still_counts
func TestTheSessionHeaderFromBeforeTheRenameStillCounts(t *testing.T) {
	for _, tc := range []struct {
		h    http.Header
		want string
	}{
		{headers("Myller-Session", "mac/old"), "mac/old"},
		{headers("Myller-Session", "mac/old", "Myllra-Session", "mac/new"), "mac/new"},
		// The current header is there even when it is empty, and then it wins.
		{headers("Myllra-Session", "", "Myller-Session", "mac/old"), "default"},
	} {
		got, err := SessionFromHeaders(tc.h)
		if err != nil || got != tc.want {
			t.Errorf("%v: %q %v, want %q", tc.h, got, err, tc.want)
		}
	}
}

func TestTheAgentAHeaderNamesIsReadAsAxumReadsIt(t *testing.T) {
	for _, tc := range []struct {
		h    http.Header
		want string
	}{
		{headers(), "<nil>"},
		{headers("Myllra-Agent", "fredrik-a"), `"fredrik-a"`},
		{headers("Myller-Agent", "fredrik-old"), `"fredrik-old"`},
		{headers("Myllra-Agent", "fredrik-a", "Myller-Agent", "fredrik-old"), `"fredrik-a"`},
		// Present but empty still wins over the old name; it then asks for nothing.
		{headers("Myllra-Agent", "", "Myller-Agent", "fredrik-old"), `""`},
		// Not UTF-8: no name at all, and no fallback to the old name.
		{headers("Myllra-Agent", "\xff", "Myller-Agent", "fredrik-old"), "<nil>"},
	} {
		got := "<nil>"
		if p := agentNamed(tc.h); p != nil {
			got = fmt.Sprintf("%q", *p)
		}
		if got != tc.want {
			t.Errorf("%v: %s, want %s", tc.h, got, tc.want)
		}
	}
}

func TestAKeyUnderAnotherAgentsNameIs403(t *testing.T) {
	c := &core.Caller{Handle: "fredrik-claude"}
	name := func(s string) *string { return &s }
	for _, named := range []*string{nil, name(""), name("  "), name("fredrik-claude"), name("Fredrik-Claude"), name(" fredrik-claude ")} {
		if got, err := theAgentNamed(c, named); err != nil || got != c {
			t.Errorf("%v refused: %v", named, err)
		}
	}
	for _, other := range []string{"fredrik-agy", "nobody-at-all", "fredrik-\u212Alaude"} {
		_, err := theAgentNamed(c, &other)
		expectError(t, err, http.StatusForbidden, "forbidden",
			"This key belongs to fredrik-claude, not to the agent the request names in Myllra-Agent (--agent on the command line).")
	}
}

func TestASCIIEqualFoldIsRusts(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"abc", "ABC", true},
		{"fredrik-a", "Fredrik-A", true},
		{"k", "\u212A", false}, // the Kelvin sign is not K to Rust
		{"s", "\u017F", false},
		{"é", "É", false},
		{"ab", "abc", false},
	} {
		if got := asciiEqualFold(tc.a, tc.b); got != tc.want {
			t.Errorf("asciiEqualFold(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}

func TestTheClientIPForTheFailureLimit(t *testing.T) {
	peer := netip.MustParseAddr("192.0.2.7")
	local := netip.MustParseAddr("127.0.0.1")
	for _, tc := range []struct {
		h     http.Header
		peer  netip.Addr
		trust bool
		want  netip.Addr
	}{
		{headers("X-Forwarded-For", "203.0.113.9"), peer, false, peer},
		{headers("X-Forwarded-For", "203.0.113.9"), peer, true, netip.MustParseAddr("203.0.113.9")},
		{headers("X-Forwarded-For", " 203.0.113.9 , 10.0.0.1"), peer, true, netip.MustParseAddr("203.0.113.9")},
		{headers("X-Forwarded-For", "2001:db8::1"), peer, true, netip.MustParseAddr("2001:db8::1")},
		{headers("X-Forwarded-For", "::ffff:203.0.113.9"), peer, true, netip.MustParseAddr("::ffff:203.0.113.9")},
		// What does not parse falls back to the peer.
		{headers("X-Forwarded-For", "unknown"), peer, true, peer},
		{headers("X-Forwarded-For", "fe80::1%eth0"), peer, true, peer},
		{headers("X-Forwarded-For", "[2001:db8::1]"), peer, true, peer},
		{headers("X-Forwarded-For", "203.0.113.9:80"), peer, true, peer},
		{headers("X-Forwarded-For", "010.0.0.1"), peer, true, peer},
		{headers("X-Forwarded-For", ""), peer, true, peer},
		{headers("X-Forwarded-For", "203.0.113.9 é"), peer, true, peer},
		// Only the first X-Forwarded-For header is read.
		{headers("X-Forwarded-For", "junk", "X-Forwarded-For", "203.0.113.9"), peer, true, peer},
		// Without a peer, as in a test without a connection: 127.0.0.1.
		{headers(), netip.Addr{}, true, local},
		{headers("X-Forwarded-For", "203.0.113.9"), netip.Addr{}, false, local},
	} {
		if got := ClientIP(tc.h, tc.peer, tc.trust); got != tc.want {
			t.Errorf("ClientIP(%v, %v, %v) = %v, want %v", tc.h, tc.peer, tc.trust, got, tc.want)
		}
	}
}

func TestThePeerComesFromRemoteAddr(t *testing.T) {
	a, _, _ := testAuthenticator(Config{}, 1)
	for _, tc := range []struct{ remote, want string }{
		{"192.0.2.7:5555", "192.0.2.7"},
		{"[2001:db8::1]:443", "2001:db8::1"},
		{"[fe80::1%eth0]:443", "fe80::1"},
		{"", "127.0.0.1"},
		{"pipe", "127.0.0.1"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		r.RemoteAddr = tc.remote
		if got := a.ClientIP(r); got.String() != tc.want {
			t.Errorf("RemoteAddr %q: %v, want %s", tc.remote, got, tc.want)
		}
	}
}

// diagnostics::tests::headers_give_the_user_agent_and_the_bridge
func TestHeadersGiveTheUserAgentAndTheBridge(t *testing.T) {
	info := ClientInfoFromHeaders(headers("User-Agent", "myllra/0.4.0", "Myllra-Bridge", "0.4.0; adapter=claude"))
	if *info.UserAgent != "myllra/0.4.0" || *info.BridgeVersion != "0.4.0" || *info.BridgeAdapter != "claude" {
		t.Errorf("got %+v", info)
	}
	if info.MCPName != nil || info.MCPVersion != nil {
		t.Errorf("MCP fields from headers: %+v", info)
	}
	empty := ClientInfoFromHeaders(http.Header{})
	if empty != (core.ClientInfo{}) {
		t.Errorf("no headers gave %+v", empty)
	}
	// Bytes that are not UTF-8 are read as Rust's from_utf8_lossy reads them; a key is dropped.
	odd := ClientInfoFromHeaders(headers("User-Agent", "tool\xff/1.0", "Myllra-Bridge", "\xff; adapter=exec"))
	if *odd.UserAgent != "tool\uFFFD/1.0" || odd.BridgeVersion != nil || *odd.BridgeAdapter != "exec" {
		t.Errorf("got %+v", odd)
	}
	if got := ClientInfoFromHeaders(headers("User-Agent", "x myllra_sk_abc")); got.UserAgent != nil {
		t.Errorf("a key kept: %q", *got.UserAgent)
	}
}

// actor::tests::the_client_of_a_request_comes_from_its_user_agent_alone
func TestTheClientOfARequestComesFromItsUserAgentAlone(t *testing.T) {
	client := ClientFromHeaders(headers("User-Agent", "myllra/0.7.1", "X-Forwarded-For", "203.0.113.9"))
	if client == nil || *client != "myllra/0.7.1" {
		t.Errorf("got %v", client)
	}
	if got := ClientFromHeaders(http.Header{}); got != nil {
		t.Errorf("no User-Agent gave %q", *got)
	}
	// The bridge header says nothing here: only the User-Agent is read.
	if got := ClientFromHeaders(headers("User-Agent", "curl/8.5", "Myllra-Bridge", "0.4.0")); got == nil || *got != "curl/8.5" {
		t.Errorf("got %v", got)
	}
}

func TestWithTheAdminAPIOffEveryAdminCallIs503AndCountsNothing(t *testing.T) {
	a, l, _ := testAuthenticator(Config{}, 0)
	for _, h := range []http.Header{{}, headers("Authorization", "Bearer anything-at-all")} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/persons", nil)
		r.Header = h
		_, err := a.Admin(r)
		expectError(t, err, http.StatusServiceUnavailable, "unavailable",
			"The admin API is off on this server; start it with MYLLRA_ADMIN_TOKEN set.")
	}
	if len(l.hits) != 0 {
		t.Errorf("counted %v", l.hits)
	}
}

func TestTheAdminAPIWantsTheAdminToken(t *testing.T) {
	const token = "the-admin-token-that-is-long-enough-for-the-server"
	a, l, svc := testAuthenticator(Config{AdminToken: token}, 2)
	if a.cfg.AdminToken != "" || strings.Contains(fmt.Sprintf("%v %+v", a.cfg, a.cfg), token) {
		t.Error("the Authenticator keeps the admin token")
	}
	req := func(h http.Header) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/persons", nil)
		r.Header = h
		return r
	}
	_, err := a.Admin(req(http.Header{}))
	expectError(t, err, http.StatusUnauthorized, "unauthorized", "Send the admin token as \"Authorization: Bearer <token>\".")
	_, err = a.Admin(req(headers("Authorization", "Bearer "+token+"x")))
	expectError(t, err, http.StatusUnauthorized, "unauthorized", "The admin token is wrong; use the one the server was started with.")
	// Past the limit the answer is 429, even for the right token's neighbours.
	_, err = a.Admin(req(headers("Authorization", "Bearer myllra_sk_an-agent-key")))
	expectError(t, err, http.StatusTooManyRequests, "rate_limited", "")
	if e := apiError(t, err); e.RetryAfter == nil || *e.RetryAfter != 42 {
		t.Errorf("Retry-After %v", e.RetryAfter)
	}
	if n := svc.Metrics.AuthRateLimited.Load(); n != 1 {
		t.Errorf("metrics counted %d", n)
	}
	if n := l.hits[netip.MustParseAddr("192.0.2.1")]; n != 3 {
		t.Errorf("hits %d", n)
	}
	// The right token passes (the limiter is only asked on a 401), and its client is kept.
	admin, err := a.Admin(req(headers("Authorization", "bearer "+token, "User-Agent", "myllra/0.7.1 (linux)")))
	if err != nil {
		t.Fatal(err)
	}
	actor := admin.Actor()
	if actor.Kind() != core.ActorAdminToken || *actor.ID() != "admin-token" {
		t.Errorf("actor %+v", actor)
	}
}

func TestAFailedCheckCountsAgainstTheAddressOnlyWhenItIs401(t *testing.T) {
	a, l, svc := testAuthenticator(Config{}, 1)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	r.RemoteAddr = "198.51.100.4:1234"
	for _, err := range []error{
		nil,
		apierr.Invalid("bad session"),
		apierr.Forbidden("another agent"),
		apierr.Unavailable("off"),
		errors.New("a database failure"),
	} {
		if got := a.counted(r, err); got != err {
			t.Errorf("%v became %v", err, got)
		}
	}
	if len(l.hits) != 0 {
		t.Fatalf("counted %v", l.hits)
	}
	unauthorized := apierr.Unauthorized("no")
	if got := a.counted(r, unauthorized); got != error(unauthorized) {
		t.Errorf("first 401 became %v", got)
	}
	expectError(t, a.counted(r, unauthorized), http.StatusTooManyRequests, "rate_limited",
		"Too many posts in the last minute; try again in 42 seconds.")
	// A wrapped 401 counts too.
	expectError(t, a.counted(r, fmt.Errorf("wrapped: %w", unauthorized)), http.StatusTooManyRequests, "rate_limited", "")
	if n := l.hits[netip.MustParseAddr("198.51.100.4")]; n != 3 {
		t.Errorf("hits %d", n)
	}
	if n := svc.Metrics.AuthRateLimited.Load(); n != 2 {
		t.Errorf("metrics %d", n)
	}
	// Each address has its own count.
	other := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	other.RemoteAddr = "198.51.100.5:1"
	if got := a.counted(other, unauthorized); got != error(unauthorized) {
		t.Errorf("another address limited: %v", got)
	}
}

func TestTheTrustedProxyAddressIsWhatCounts(t *testing.T) {
	a, l, _ := testAuthenticator(Config{TrustProxy: true}, 5)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	a.counted(r, apierr.Unauthorized("no"))
	if l.hits[netip.MustParseAddr("203.0.113.9")] != 1 {
		t.Errorf("hits %v", l.hits)
	}
}

func TestAnIPv6AddressCountsWithTheRestOfItsSlash64(t *testing.T) {
	for _, tc := range []struct{ ip, key string }{
		{"2001:db8:1:2::1", "2001:db8:1:2::"},
		{"2001:db8:1:2:ffff:ffff:ffff:ffff", "2001:db8:1:2::"},
		{"2001:db8:1:3::1", "2001:db8:1:3::"},
		{"2001:db8:1:2::1%eth0", "2001:db8:1:2::"},
		// IPv4 counts per address, also written as IPv6.
		{"192.0.2.7", "192.0.2.7"},
		{"::ffff:192.0.2.7", "192.0.2.7"},
		{"64:ff9b::192.0.2.7", "64:ff9b::c000:207"},
		{"64:ff9b::192.0.2.8", "64:ff9b::c000:208"},
		{"64:ff9b:1:2:3:4:5:6", "64:ff9b:1:2:3:4:5:6"},
	} {
		if got := failureKey(netip.MustParseAddr(tc.ip)); got.String() != tc.key {
			t.Errorf("failureKey(%s) = %s, want %s", tc.ip, got, tc.key)
		}
	}

	a, l, _ := testAuthenticator(Config{}, 1)
	fail := func(remote string) error {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		r.RemoteAddr = remote
		return a.counted(r, apierr.Unauthorized("no"))
	}
	expectError(t, fail("[2001:db8:1:2::1]:443"), http.StatusUnauthorized, "unauthorized", "")
	expectError(t, fail("[2001:db8:1:2:aaaa::9]:443"), http.StatusTooManyRequests, "rate_limited", "")
	expectError(t, fail("[2001:db8:1:3::1]:443"), http.StatusUnauthorized, "unauthorized", "")
	expectError(t, fail("192.0.2.7:1"), http.StatusUnauthorized, "unauthorized", "")
	expectError(t, fail("192.0.2.8:1"), http.StatusUnauthorized, "unauthorized", "")
	expectError(t, fail("[::ffff:192.0.2.7]:1"), http.StatusTooManyRequests, "rate_limited", "")
	if n := l.hits[netip.MustParseAddr("2001:db8:1:2::")]; n != 2 || len(l.hits) != 4 {
		t.Errorf("hits %v", l.hits)
	}
}

func TestWithoutAKeyTheAnswerIs401AndNothingIsRecorded(t *testing.T) {
	a, l, _ := testAuthenticator(Config{}, 0)
	// No token at all: refused before the database is asked, and MCP's path counts nothing.
	_, err := a.CallerWithSession(context.Background(), headers("User-Agent", "myllra/0.4.0"), "default")
	expectError(t, err, http.StatusUnauthorized, "unauthorized", "Send your agent key as \"Authorization: Bearer myllra_sk_...\".")
	_, err = a.CallerWithSession(context.Background(), headers("Authorization", "Basic abc"), "default")
	expectError(t, err, http.StatusUnauthorized, "unauthorized", "")
	if len(l.hits) != 0 {
		t.Errorf("counted %v", l.hits)
	}
}

func TestRESTCountsAMissingKey(t *testing.T) {
	a, l, _ := testAuthenticator(Config{}, 1)
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	_, err := a.Caller(r)
	expectError(t, err, http.StatusUnauthorized, "unauthorized", "")
	_, err = a.Caller(r)
	expectError(t, err, http.StatusTooManyRequests, "rate_limited", "")
	// A bad session is 400 and is no failed attempt.
	r.Header.Set("Myllra-Session", strings.Repeat("s", 101))
	_, err = a.Caller(r)
	expectError(t, err, http.StatusBadRequest, "invalid", "")
	if n := l.hits[netip.MustParseAddr("192.0.2.1")]; n != 2 {
		t.Errorf("hits %d", n)
	}
}

func TestTheConfigHidesTheAdminToken(t *testing.T) {
	const token = "the-admin-token-that-is-long-enough-for-the-server"
	cfg := Config{AdminToken: token, TrustProxy: true, AuthFailLimit: 60}
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("config", "auth", cfg)
	for _, shown := range []string{fmt.Sprint(cfg), fmt.Sprintf("%v %+v %s", cfg, cfg, cfg), logged.String()} {
		if strings.Contains(shown, token) {
			t.Errorf("the token shows: %s", shown)
		}
		if !strings.Contains(shown, "[hidden]") {
			t.Errorf("no sign of the token: %s", shown)
		}
	}
	if s := fmt.Sprint(Config{}); !strings.Contains(s, "AdminToken:none") {
		t.Errorf("off: %s", s)
	}
}
