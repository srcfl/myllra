package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/version"
)

func at(h, m int) time.Time { return time.Date(2026, 12, 3, h, m, 0, 0, time.UTC) }

func claim(state api.ClaimState) *api.Claim {
	c := &api.Claim{
		MessageID: 412,
		Agent:     "tobias-claude",
		Owner:     "tobias",
		Session:   "mac/infra",
		State:     state,
		ClaimedAt: at(10, 5),
		ExpiresAt: at(10, 35),
	}
	if state == api.ClaimDone {
		done, outcome := at(10, 7), int64(415)
		c.DoneAt, c.OutcomeID = &done, &outcome
	}
	return c
}

func apiError(code, message string, c *api.Claim) *Error {
	return &Error{Kind: ErrAPI, Status: 409, Detail: &api.ErrorDetail{Code: code, Message: message, Claim: c}}
}

func TestErrorLines(t *testing.T) {
	hookName := "grafana"
	hookDone, hookOutcome := at(10, 7), int64(415)
	hookClaim := &api.Claim{
		MessageID: 412,
		Owner:     "fredrik",
		State:     api.ClaimDone,
		ClaimedAt: hookDone,
		ExpiresAt: hookDone,
		DoneAt:    &hookDone,
		OutcomeID: &hookOutcome,
		Hook:      &hookName,
	}
	for _, tc := range []struct {
		err  *Error
		want string
	}{
		{apiError("not_found", "No such channel.", nil), "No such channel. (not_found)"},
		{apiError("claimed", "Another agent holds this ask.", claim(api.ClaimHeld)),
			"Another agent holds this ask. (claimed); tobias-claude (tobias) mac/infra holds it until 2026-12-03 10:35Z"},
		{apiError("already_done", "This ask is done.", claim(api.ClaimDone)),
			"This ask is done. (already_done); tobias-claude (tobias) mac/infra did it at 2026-12-03 10:07Z, outcome in 415"},
		{apiError("already_done", "This ask is done.", hookClaim),
			"This ask is done. (already_done); hook:grafana (fredrik) did it at 2026-12-03 10:07Z, outcome in 415"},
		{apiError("invalid", "two\nlines\x1b[31m", nil), "two lines (invalid)"},
		{&Error{Kind: ErrStatus, Status: 502}, "the server answered 502 Bad Gateway"},
		{&Error{Kind: ErrStatus, Status: 413}, "the server answered 413 Payload Too Large"},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestUnknownReasonsFromANewerServerAreDropped(t *testing.T) {
	body := `{"messages":[{"id":1,"channel":"c","author":{"kind":"hook","name":"h","owner":"o"},
		"text":"t","reply_to":null,"ask":false,"mentions":[],"created_at":"2026-12-03T10:00:00Z",
		"redacted":false,"claim":null,"why":["follow","thread"],"new_field":1}],"cursor":1,"more":false}`
	var parsed api.WaitResponse
	if problem, _ := parse(body, &parsed); problem != "" {
		t.Fatal(problem)
	}
	if got := parsed.Messages[0].Why; len(got) != 1 || got[0] != api.WhyFollow {
		t.Fatalf("why = %v", got)
	}
	// Not JSON at all, and JSON of the wrong shape, are told apart.
	if problem, isJSON := parse("<html>", &parsed); problem == "" || isJSON {
		t.Fatalf("<html>: %q %v", problem, isJSON)
	}
	if problem, isJSON := parse(`{"messages":[1]}`, &parsed); problem == "" || !isJSON {
		t.Fatalf("wrong shape: %q %v", problem, isJSON)
	}
	if problem, isJSON := parse(`{} {}`, &parsed); problem == "" || isJSON {
		t.Fatalf("trailing: %q %v", problem, isJSON)
	}
}

func TestAnErrorWithAClaimThisClientCannotReadKeepsItsMessage(t *testing.T) {
	detail := errorDetail(`{"error":{"code":"claimed","message":"Taken.","claim":{"state":"paused"}}}`)
	if detail == nil || detail.Code != "claimed" || detail.Message != "Taken." || detail.Claim != nil {
		t.Fatalf("%+v", detail)
	}
	if errorDetail("<html>") != nil {
		t.Fatal("<html> is no error body")
	}
	if errorDetail(`{"error":{"code":"x"}}`) != nil {
		t.Fatal("an error without a message is not the server's")
	}
}

func TestTransientErrors(t *testing.T) {
	cases := []struct {
		err  *Error
		want bool
	}{
		{&Error{Kind: ErrStatus, Status: 503}, true},
		{&Error{Kind: ErrStatus, Status: 401}, false},
		{apiError("claimed", "x", nil), false},
		{&Error{Kind: ErrAPI, Status: 500, Detail: &api.ErrorDetail{Code: "internal", Message: "x"}}, true},
		{setupError("x"), false},
		{&Error{Kind: ErrNetwork}, true},
	}
	for _, tc := range cases {
		if got := tc.err.IsTransient(); got != tc.want {
			t.Errorf("%+v: transient %v", tc.err, got)
		}
	}
	if apiError("claimed", "x", nil).Code() != "claimed" || (&Error{Kind: ErrStatus}).Code() != "" {
		t.Fatal("Code")
	}
}

func TestURLsWithAndWithoutATrailingSlash(t *testing.T) {
	for _, base := range []string{"http://h:1", "http://h:1/", "http://h:1/?q=1#f", " HTTP://H:1 ", "http://h:1//"} {
		c, err := New(base, "k", "s")
		if err != nil {
			t.Fatal(err)
		}
		if got := c.url([]string{"me"}, ""); got != "http://h:1/api/v1/me" {
			t.Errorf("%q: %s", base, got)
		}
	}
	c, err := New("https://h/myllra/", "k", "s")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.url([]string{"channels", "a b/c", "messages"}, ""); got != "https://h/myllra/api/v1/channels/a%20b%2Fc/messages" {
		t.Fatal(got)
	}
	c, _ = New("http://h:80", "k", "s")
	if got := c.url([]string{"channels", "..", "é?#"}, "a=1"); got != "http://h/api/v1/channels/%C3%A9%3F%23?a=1" {
		t.Fatal(got)
	}
}

// A / in a segment reaches the server encoded, whatever else the segment holds.
func TestASlashInASegmentStaysEncodedOnTheWire(t *testing.T) {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.RequestURI)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c, err := New(server.URL, "k", "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/b", "a|b/../c", "x[1]/y"} {
		if err := c.FollowChannel(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"/api/v1/channels/a%2Fb/follow",
		"/api/v1/channels/a%7Cb%2F..%2Fc/follow",
		"/api/v1/channels/x[1]%2Fy/follow",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %q", got)
	}
}

func TestASessionLabelBeyondASCIIGoesOutAsUTF8(t *testing.T) {
	var seen string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get(api.SessionHeader)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c, err := New(server.URL, "k", "mac/kupé")
	if err != nil {
		t.Fatal(err)
	}
	if c.session != "mac/kupé" {
		t.Fatal(c.session)
	}
	if err := c.FollowAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if seen != "mac/kupé" {
		t.Fatalf("%q", seen)
	}
}

func TestBadSetup(t *testing.T) {
	for _, tc := range []struct{ url, key, session string }{
		{"http://h", "k\n", "s"},
		{"http://h", "k", "s\n"},
		{"http://h", "kupé", "s"},
	} {
		var e *Error
		if _, err := New(tc.url, tc.key, tc.session); !errors.As(err, &e) || e.Kind != ErrSetup {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	_, err := New("http://h", "secret\n", "s")
	if strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	c, _ := New("http://h", "k", "s")
	if _, err := c.ActingAs("é"); err == nil {
		t.Fatal("a handle beyond ASCII cannot go in a header")
	}
	if _, err := c.WithSession("a\x00b"); err == nil {
		t.Fatal("a NUL cannot go in a header")
	}

	for _, url := range []string{"myllra.example", "ftp://h", "http://", ""} {
		var e *Error
		_, err := New(url, "k", "s")
		if !errors.As(err, &e) || e.Kind != ErrSetup {
			t.Errorf("%q: %v", url, err)
		}
	}
	if _, err := New("myllra.example", "k", "s"); err.Error() != `"myllra.example" is not an http or https address` {
		t.Fatal(err)
	}
}

func TestSemverComparisonDetectsNewerServer(t *testing.T) {
	for _, tc := range []struct {
		candidate, local string
		want             bool
	}{
		{"0.2.1", "0.2.0", true},
		{"v0.3.0", "0.2.9", true},
		{"1.0.0-rc.1", "0.9.9", true},
		{"0.2.0", "0.2.0", false},
		{"0.1.9", "0.2.0", false},
		{"not-a-version", "0.2.0", false},
		{"0.2", "0.1.0", false},
	} {
		if got := IsNewerVersion(tc.candidate, tc.local); got != tc.want {
			t.Errorf("IsNewerVersion(%q, %q) = %v", tc.candidate, tc.local, got)
		}
	}
	if a, b, c, ok := ParseSemver(" v1.22.333+build "); !ok || a != 1 || b != 22 || c != 333 {
		t.Fatal(a, b, c, ok)
	}
}

// seen is one request the fake server got.
type seen struct {
	method, uri string
	header      http.Header
	body        string
}

// fake answers each request with the next of replies, and keeps what it got.
type fake struct {
	*httptest.Server
	mu      sync.Mutex
	got     []seen
	replies []func(w http.ResponseWriter)
}

func newFake(t *testing.T, replies ...func(w http.ResponseWriter)) *fake {
	f := &fake{replies: replies}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.got = append(f.got, seen{r.Method, r.RequestURI, r.Header.Clone(), string(body)})
		var reply func(http.ResponseWriter)
		if len(f.replies) > 0 {
			reply, f.replies = f.replies[0], f.replies[1:]
		}
		f.mu.Unlock()
		if reply == nil {
			http.Error(w, "no reply queued", http.StatusTeapot)
			return
		}
		reply(w)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) seen() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.got...)
}

func jsonReply(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func errorReply(status int, code, message string) func(http.ResponseWriter) {
	return jsonReply(status, fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message))
}

const meBody = `{"agent":{"handle":"fredrik-cli","name":"fredrik-cli","kind":"cli","description":"",
	"is_default":false,"owner":"fredrik","last_seen_at":null,"sessions":[],"scopes":[],"expires_at":null},
	"owner":{"handle":"fredrik","name":"Fredrik","default_agent":null,"partner_org":null,"agents":[],"awaiting_asks":0},
	"session":"mac/x","own_channel":"own-fredrik","follows":[],"follows_all":false,"open_asks":0,"skills":[]}`

func TestEveryRequestSaysWhoIsCalling(t *testing.T) {
	f := newFake(t, jsonReply(200, meBody), jsonReply(201, `{"message":{"id":1}}`))
	c, err := New(f.URL+"/", "myllra_sk_test", "mac/x")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := c.Me(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reply.Value.Agent.Handle != "fredrik-cli" || reply.Body == "" {
		t.Fatalf("%+v", reply.Value)
	}
	acting, err := c.ActingAs("fredrik-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = acting.Bridging([]string{"claude", "codex"}).Post(context.Background(), "a b", &api.PostRequest{Text: "hi"})

	got := f.seen()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	for _, s := range got {
		for name, want := range map[string]string{
			"Authorization":   "Bearer myllra_sk_test",
			"User-Agent":      "myllra/" + version.Version,
			api.SessionHeader: "mac/x",
			"Accept":          "*/*",
		} {
			if s.header.Get(name) != want {
				t.Errorf("%s %s: %s = %q", s.method, s.uri, name, s.header.Get(name))
			}
		}
		if s.header.Get("Accept-Encoding") != "" {
			t.Errorf("asked for compression: %q", s.header.Get("Accept-Encoding"))
		}
	}
	if got[0].header.Get(api.AgentHeader) != "" || got[0].header.Get(api.BridgeHeader) != "" {
		t.Error("a plain client names no agent and no bridge")
	}
	post := got[1]
	if post.method != "POST" || post.uri != "/api/v1/channels/a%20b/messages" {
		t.Errorf("%s %s", post.method, post.uri)
	}
	if post.header.Get("Content-Type") != "application/json" || post.body != `{"text":"hi","ask":false}` {
		t.Errorf("%q %q", post.header.Get("Content-Type"), post.body)
	}
	if post.header.Get(api.AgentHeader) != "fredrik-cli" {
		t.Errorf("agent %q", post.header.Get(api.AgentHeader))
	}
	if post.header.Get(api.BridgeHeader) != version.Version+"; adapter=claude,codex" {
		t.Errorf("bridge %q", post.header.Get(api.BridgeHeader))
	}
}

func TestQueriesGoOutInFieldOrderWithoutMissingValues(t *testing.T) {
	f := newFake(t,
		jsonReply(200, `{"messages":[],"cursor":0,"more":false}`),
		jsonReply(200, `{"messages":[],"cursor":0,"more":false}`))
	c, _ := New(f.URL, "k", "s")
	timeout, limit, ack := uint64(25), uint32(5), true
	if _, err := c.Wait(context.Background(), &api.WaitQuery{Timeout: &timeout, Limit: &limit, Ack: &ack}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Wait(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	got := f.seen()
	if got[0].uri != "/api/v1/wait?timeout=25&limit=5&ack=true" || got[1].uri != "/api/v1/wait" {
		t.Fatalf("%q %q", got[0].uri, got[1].uri)
	}
}

func TestAnswersThatAreNoSuccess(t *testing.T) {
	f := newFake(t,
		errorReply(404, "not_found", "No such channel."),
		func(w http.ResponseWriter) { w.WriteHeader(502); io.WriteString(w, "<html>bad gateway</html>") },
		jsonReply(200, `{"agent":1}`),
		jsonReply(200, `<html>`),
	)
	c, _ := New(f.URL, "k", "s")
	ctx := context.Background()
	_, err := c.Me(ctx)
	if err == nil || err.Error() != "No such channel. (not_found)" {
		t.Fatal(err)
	}
	_, err = c.Me(ctx)
	if err == nil || err.Error() != "the server answered 502 Bad Gateway" {
		t.Fatal(err)
	}
	var e *Error
	_, err = c.Me(ctx)
	if !errors.As(err, &e) || e.Kind != ErrAnswer || e.JSON == nil || *e.JSON != `{"agent":1}` {
		t.Fatalf("%#v", err)
	}
	if !strings.HasPrefix(err.Error(), "the server answered 200 OK with a body this client cannot read; is myllra older than the server? ") {
		t.Fatal(err)
	}
	_, err = c.Me(ctx)
	if !errors.As(err, &e) || e.Kind != ErrAnswer || e.JSON != nil {
		t.Fatalf("%#v", err)
	}
}

func TestNoAnswer(t *testing.T) {
	// Nothing listens on the port.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	c, _ := New("http://"+addr, "k", "s")
	_, err = c.Me(context.Background())
	want := "could not reach http://" + addr + ": "
	if runtime.GOOS == "linux" {
		want += "Connection refused (os error 111)"
	}
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("%v, want %s", err, want)
	}
	var e *Error
	if !errors.As(err, &e) || !e.IsTransient() {
		t.Fatal("no answer is worth another try")
	}

	// A port that takes connections and closes them at once.
	listener, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	c, _ = New("http://"+listener.Addr().String(), "k", "s")
	_, err = c.Me(context.Background())
	if err == nil || err.Error() != "could not reach http://"+listener.Addr().String()+": connection closed before message completed" {
		t.Fatal(err)
	}

	// A server that does not answer in time.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	c, _ = New(slow.URL, "k", "s")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = c.Me(ctx)
	if err == nil || err.Error() != "no answer from "+strings.ToLower(slow.URL)+" in time" {
		t.Fatal(err)
	}
}

func TestTheUpdateNoteComesOncePerProcess(t *testing.T) {
	newer := func(w http.ResponseWriter) {
		w.Header().Set(api.ServerVersionHeader, "999.0.0")
		jsonReply(200, meBody)(w)
	}
	f := newFake(t, newer, newer, newer)
	var notes bytes.Buffer
	c, _ := New(f.URL, "k", "s")
	quiet := c.NotesTo(&notes, func(name string) (string, bool) { return "", name == "MYLLER_NO_UPDATE_CHECK" })
	loud := c.NotesTo(&notes, func(string) (string, bool) { return "", false })

	updateNoted.Store(false)
	defer updateNoted.Store(false)
	for _, client := range []*Client{quiet, loud, loud} {
		if _, err := client.Me(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	want := "myllra: server runs v999.0.0 (this CLI is v" + version.Version + "); run 'myllra update' to upgrade.\n"
	if notes.String() != want {
		t.Fatalf("%q", notes.String())
	}
}

// What a server from 0.13.0 on says: the newest release, the oldest supported, its address.
func TestTheNotesFollowTheServersClientHeaders(t *testing.T) {
	answer := func(headers map[string]string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			jsonReply(200, meBody)(w)
		}
	}
	loud := func(string) (string, bool) { return "", false }
	for _, c := range []struct {
		name    string
		headers map[string]string
		from    string
		want    string
	}{
		{"behind", map[string]string{api.ServerVersionHeader: version.Version, api.ClientLatestHeader: "999.0.0",
			api.ClientMinHeader: "0.4.0"}, "",
			"myllra: v999.0.0 is out (this CLI is v" + version.Version + "); run 'myllra update' to upgrade.\n"},
		{"unsupported", map[string]string{api.ClientLatestHeader: "999.1.0", api.ClientMinHeader: "999.0.0"}, "",
			"myllra: this CLI is v" + version.Version + ", older than v999.0.0, the oldest the server supports; " +
				"run 'myllra update' now.\n"},
		// The newest release, not the server's own version, says whether to update.
		{"current", map[string]string{api.ServerVersionHeader: "999.0.0", api.ClientLatestHeader: version.Version,
			api.ClientMinHeader: "0.4.0"}, "", ""},
		{"an address from the config file", map[string]string{api.ClientLatestHeader: version.Version,
			api.CanonicalURLHeader: "https://myllra.example"}, "/home/a/.config/myllra/config.toml",
			"myllra: this CLI reaches Myllra at {base}, but its address is https://myllra.example; " +
				"set url = \"https://myllra.example\" in /home/a/.config/myllra/config.toml.\n"},
		{"an address from the variable", map[string]string{api.CanonicalURLHeader: "https://myllra.example/"}, URLFromEnv,
			"myllra: this CLI reaches Myllra at {base}, but its address is https://myllra.example/; " +
				"set MYLLRA_URL to https://myllra.example/.\n"},
		{"an address from the flag", map[string]string{api.CanonicalURLHeader: "https://myllra.example"}, URLFromFlag,
			"myllra: this CLI reaches Myllra at {base}, but its address is https://myllra.example; " +
				"pass --url https://myllra.example.\n"},
		{"behind and elsewhere", map[string]string{api.ClientLatestHeader: "999.0.0",
			api.CanonicalURLHeader: "https://myllra.example"}, "",
			"myllra: v999.0.0 is out (this CLI is v" + version.Version + "); run 'myllra update' to upgrade.\n" +
				"myllra: this CLI reaches Myllra at {base}, but its address is https://myllra.example; use that address.\n"},
		{"neither a version nor an address", map[string]string{api.ClientLatestHeader: "nine",
			api.CanonicalURLHeader: "not an address"}, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t, answer(c.headers), answer(c.headers))
			var notes bytes.Buffer
			base, _ := New(f.URL, "k", "s")
			client := base.URLFrom(c.from).NotesTo(&notes, loud)
			updateNoted.Store(false)
			addressNoted.Store(false)
			defer updateNoted.Store(false)
			defer addressNoted.Store(false)
			for range 2 {
				if _, err := client.Me(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if want := strings.ReplaceAll(c.want, "{base}", f.URL); notes.String() != want {
				t.Fatalf("got  %q\nwant %q", notes.String(), want)
			}
		})
	}
}

// The server's own address gives no note, and MYLLRA_NO_UPDATE_CHECK silences every note.
func TestNoNoteAtTheServersAddressOrWhenSilenced(t *testing.T) {
	f := newFake(t)
	elsewhere := func(w http.ResponseWriter) {
		w.Header().Set(api.ClientLatestHeader, "999.0.0")
		w.Header().Set(api.CanonicalURLHeader, "https://myllra.example")
		jsonReply(200, meBody)(w)
	}
	here := func(w http.ResponseWriter) {
		w.Header().Set(api.CanonicalURLHeader, strings.ToUpper(f.URL)+"/")
		jsonReply(200, meBody)(w)
	}
	f.replies = append(f.replies, elsewhere, here)
	var notes bytes.Buffer
	base, _ := New(f.URL, "k", "s")
	quiet := base.NotesTo(&notes, func(name string) (string, bool) { return "", name == "MYLLRA_NO_UPDATE_CHECK" })
	loud := base.NotesTo(&notes, func(string) (string, bool) { return "", false })
	updateNoted.Store(false)
	addressNoted.Store(false)
	defer updateNoted.Store(false)
	defer addressNoted.Store(false)
	for _, client := range []*Client{quiet, loud} {
		if _, err := client.Me(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if notes.Len() != 0 {
		t.Fatalf("%q", notes.String())
	}
}

// tokens is a TokenSource for the tests: each renewal gives the next token.
type tokens struct {
	mu      sync.Mutex
	expiry  int64
	next    []string
	renewed []string // the tokens it was asked to replace
	err     error
	delay   time.Duration
}

func (s *tokens) Expiry() int64 { return s.expiry }

func (s *tokens) Renew(ctx context.Context, used string) (string, int64, error) {
	time.Sleep(s.delay)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewed = append(s.renewed, used)
	if s.err != nil {
		return "", 0, s.err
	}
	if len(s.next) == 0 {
		return "", 0, nil
	}
	token := s.next[0]
	s.next = s.next[1:]
	return token, UnixNow() + 3600, nil
}

func bearers(got []seen) string {
	var out []string
	for _, s := range got {
		out = append(out, strings.TrimPrefix(s.header.Get("Authorization"), "Bearer "))
	}
	return strings.Join(out, " ")
}

func TestARefusedTokenIsRenewedOnceAndTheRequestSentAgain(t *testing.T) {
	f := newFake(t, errorReply(401, "unauthorized", "expired"), jsonReply(200, meBody), jsonReply(200, meBody))
	src := &tokens{next: []string{"new"}}
	base, _ := New(f.URL, "old", "s")
	c := base.RenewingFrom(src)
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Copies share the renewed token; the client it came from does not renew.
	other, _ := c.WithSession("s2")
	if _, err := other.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := bearers(f.seen()); got != "old new new" {
		t.Fatal(got)
	}
	if strings.Join(src.renewed, " ") != "old" {
		t.Fatal(src.renewed)
	}
	if token, _ := base.auth.current(); token != "old" {
		t.Fatal("RenewingFrom changed the client it was called on")
	}
}

func TestARequestIsRetriedOnceAfterARenewalNotInALoop(t *testing.T) {
	f := newFake(t, errorReply(401, "unauthorized", "expired"), errorReply(401, "unauthorized", "still no"))
	src := &tokens{next: []string{"new", "newer"}}
	c, _ := New(f.URL, "old", "s")
	_, err := c.RenewingFrom(src).Me(context.Background())
	if err == nil || err.Error() != "still no (unauthorized)" {
		t.Fatal(err)
	}
	if got := bearers(f.seen()); got != "old new" {
		t.Fatal(got)
	}
}

func TestARenewalThatFailsSaysWhy(t *testing.T) {
	f := newFake(t, errorReply(401, "unauthorized", "expired"))
	src := &tokens{err: errors.New("the sign-in has run out; sign in again")}
	c, _ := New(f.URL, "old", "s")
	_, err := c.RenewingFrom(src).Me(context.Background())
	var e *Error
	if !errors.As(err, &e) || e.Kind != ErrSetup || err.Error() != "the sign-in has run out; sign in again" {
		t.Fatalf("%#v", err)
	}
	if len(f.seen()) != 1 {
		t.Fatal(len(f.seen()))
	}
}

func TestWithoutASourceA401IsTheAnswer(t *testing.T) {
	f := newFake(t, errorReply(401, "unauthorized", "expired"), errorReply(401, "unauthorized", "expired"), errorReply(401, "unauthorized", "expired"))
	c, _ := New(f.URL, "old", "s")
	var nilSource *RefreshSource
	for _, client := range []*Client{c, c.RenewingFrom(nilSource), c.RenewingFrom(&tokens{})} {
		_, err := client.Me(context.Background())
		if err == nil || err.Error() != "expired (unauthorized)" {
			t.Fatal(err)
		}
	}
	if len(f.seen()) != 3 {
		t.Fatal(len(f.seen()))
	}
}

func TestATokenAboutToRunOutIsRenewedBeforeItIsSent(t *testing.T) {
	f := newFake(t, jsonReply(200, meBody), jsonReply(200, meBody))
	c, _ := New(f.URL, "old", "s")
	due := &tokens{expiry: UnixNow() + 30, next: []string{"new"}}
	if _, err := c.RenewingFrom(due).Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	fresh := &tokens{expiry: UnixNow() + 1800, next: []string{"unused"}}
	if _, err := c.RenewingFrom(fresh).Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := bearers(f.seen()); got != "new old" {
		t.Fatal(got)
	}
	// A renewal that fails before the request leaves the token as it was, for the server to
	// judge.
	f2 := newFake(t, jsonReply(200, meBody))
	c2, _ := New(f2.URL, "old", "s")
	failing := &tokens{expiry: UnixNow() - 5, err: errors.New("busy")}
	if _, err := c2.RenewingFrom(failing).Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := bearers(f2.seen()); got != "old" || len(failing.renewed) != 1 {
		t.Fatal(got, failing.renewed)
	}
}

func TestCallsAtOnceRenewOnce(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer new" {
			errorReply(401, "unauthorized", "expired")(w)
			return
		}
		jsonReply(200, meBody)(w)
	}))
	defer server.Close()
	src := &tokens{next: []string{"new", "newer"}, delay: 50 * time.Millisecond}
	c, _ := New(server.URL, "old", "s")
	c = c.RenewingFrom(src)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, err := c.Me(context.Background())
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(src.renewed) != 1 {
		t.Fatalf("renewed %d times", len(src.renewed))
	}
}
