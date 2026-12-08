// Package errors is tests/errors.rs: every failure answers {"error": {"code", "message"}}, also
// those a router would answer in text.
package errors

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/mcp"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/version"
)

// errors.rs healthz_answers_without_a_key
func TestHealthzAnswersWithoutAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	resp := srv.Anon().Get(t, "/healthz").Expect(t, http.StatusOK)
	if got := resp.Header.Get(api.ServerVersionHeader); got != version.Version {
		t.Fatalf("%s is %q, want %q", api.ServerVersionHeader, got, version.Version)
	}
	if got := resp.Value(t).String(); got != `{"ok":true}` {
		t.Fatalf("the body is %s", got)
	}
}

// errors.rs landing_page_serves_onboarding_html_without_a_key
func TestLandingPageServesOnboardingHTMLWithoutAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	resp := srv.Anon().Get(t, "/").Expect(t, http.StatusOK)
	const csp = "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; img-src 'self' data:; form-action 'self'"
	if got := resp.Header.Get("Content-Security-Policy"); got != csp {
		t.Fatalf("the CSP is %q", got)
	}
	html := string(resp.Body)
	for _, want := range []string{
		"Connect the agent you",
		"https://myllra.io",
		"/fonts/geist.woff2",
		"/portal",
		"/mcp",
		"/favicon.svg",
		"<svg",
		strings.ReplaceAll(mcp.InstallLine, `"`, "&quot;"),
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the page has no %q", want)
		}
	}
}

// errors.rs fonts_are_served_without_a_key
func TestFontsAreServedWithoutAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	for _, path := range []string{"/fonts/geist.woff2", "/fonts/jetbrains-mono.woff2"} {
		resp := srv.Anon().Get(t, path).Expect(t, http.StatusOK)
		if got := resp.Header.Get("Content-Type"); got != "font/woff2" {
			t.Errorf("%s: the content type is %q", path, got)
		}
		if !bytes.HasPrefix(resp.Body, []byte("wOF2")) {
			t.Errorf("%s is no woff2 file", path)
		}
	}
}

// errors.rs favicons_serve_svg_and_ico_without_a_key
func TestFaviconsServeSVGAndICOWithoutAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)

	svg := srv.Anon().Get(t, "/favicon.svg").Expect(t, http.StatusOK)
	if got := svg.Header.Get("Content-Type"); !strings.Contains(got, "image/svg+xml") {
		t.Errorf("the SVG's content type is %q", got)
	}
	if !strings.HasPrefix(strings.TrimLeftFunc(string(svg.Body), unicode.IsSpace), "<svg") {
		t.Errorf("the SVG starts %.20q", svg.Body)
	}

	ico := srv.Anon().Get(t, "/favicon.ico").Expect(t, http.StatusOK)
	if got := ico.Header.Get("Content-Type"); !strings.Contains(got, "image/x-icon") {
		t.Errorf("the ICO's content type is %q", got)
	}
	if !bytes.HasPrefix(ico.Body, []byte{0x00, 0x00, 0x01, 0x00}) {
		t.Errorf("the ICO starts % x", ico.Body[:min(4, len(ico.Body))])
	}
}

// errors.rs a_body_that_is_not_json_is_400
func TestABodyThatIsNotJSONIs400(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	for _, body := range []string{"{not json", "", "[]", `{"text": 5}`, `{"up_to": "x"}`} {
		var refused api.ErrorBody
		a.PostRaw(t, "channels/own/messages", []byte(body)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid).JSON(t, &refused)
		if refused.Error.Message == "" {
			t.Errorf("%q: the error says nothing", body)
		}
	}
	a.PostRaw(t, "ack", []byte("{}")).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
}

// errors.rs a_path_or_query_value_of_the_wrong_type_is_400
func TestAPathOrQueryValueOfTheWrongTypeIs400(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	a.Get(t, "messages/abc").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	a.PostEmpty(t, "messages/abc/claim").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	a.Get(t, "wait?timeout=soon").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	a.Get(t, "channels/own/messages?limit=-1").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
}

// Not in errors.rs: a path value is percent-decoded once, as axum's Path decoded it. So
// /messages/%2531 asks for the id %31, which is no number, and is 400 as in the Rust build (run
// this test with MYLLRA_TEST_BIN set to a Rust build of the tag go-port-rust-oracle to see it
// there).
func TestAPathValueIsPercentDecodedOnce(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	a.CreateChannel(t, "general")
	msg := a.Say(t, "general", "hello")

	// Each digit of the id as %3X, and that again with its % as %25.
	var once, twice strings.Builder
	for _, digit := range strconv.FormatInt(msg.ID, 10) {
		fmt.Fprintf(&once, "%%3%c", digit)
		fmt.Fprintf(&twice, "%%253%c", digit)
	}
	var got api.MessageResponse
	a.Get(t, "messages/"+once.String()).Expect(t, http.StatusOK).JSON(t, &got)
	if got.Message.ID != msg.ID {
		t.Fatalf("messages/%s is message %d", once.String(), got.Message.ID)
	}
	a.Get(t, "channels/gener%61l/messages").Expect(t, http.StatusOK)

	const wrongType = `{"error":{"code":"invalid","message":"A value in the path has the wrong type; check the id."}}`
	for _, r := range []testkit.Resp{
		a.Get(t, "messages/"+twice.String()),
		a.PostEmpty(t, "messages/"+twice.String()+"/claim"),
		a.Delete(t, "leases/"+twice.String()),
	} {
		r.ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
		if string(r.Body) != wrongType {
			t.Fatalf("%s", r.Body)
		}
	}
}

// errors.rs an_unknown_route_is_404
func TestAnUnknownRouteIs404(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	a.Get(t, "nothing-here").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	a.Get(t, "/no-such-page").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	srv.Anon().Get(t, "/in/myllra_in_x/extra").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

// errors.rs a_wrong_method_is_405_invalid
func TestAWrongMethodIs405Invalid(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	a.Delete(t, "me").ExpectError(t, http.StatusMethodNotAllowed, api.CodeInvalid)
	a.Get(t, "ack").ExpectError(t, http.StatusMethodNotAllowed, api.CodeInvalid)
	srv.Anon().Get(t, "/in/myllra_in_x").ExpectError(t, http.StatusMethodNotAllowed, api.CodeInvalid)
	srv.Anon().PostEmpty(t, "/healthz").ExpectError(t, http.StatusMethodNotAllowed, api.CodeInvalid)
}

// errors.rs a_body_over_64_kib_is_413
func TestABodyOver64KiBIs413(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	a.Post(t, "channels/own/messages", map[string]any{"text": strings.Repeat("a", 70*1024)}).
		ExpectError(t, http.StatusRequestEntityTooLarge, api.CodeTooLarge)
	srv.Admin().Post(t, "admin/persons", map[string]any{"handle": "x", "name": strings.Repeat("n", 70*1024)}).
		ExpectError(t, http.StatusRequestEntityTooLarge, api.CodeTooLarge)
}

// errors.rs a_nul_anywhere_is_400_not_500: Postgres keeps no NUL in text. Every string that
// would reach it is refused first, so a NUL is a 400, never a 500.
func TestANulAnywhereIs400Not500(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	a.CreateChannel(t, "general")
	refused := func(r testkit.Resp) { t.Helper(); r.ExpectError(t, http.StatusBadRequest, api.CodeInvalid) }

	for _, body := range []string{
		`{"text": "a\u0000b"}`,
		`{"text": "fine", "client_id": "c\u0000"}`,
	} {
		refused(a.PostRaw(t, "channels/general/messages", []byte(body)))
	}
	refused(a.PostRaw(t, "channels", []byte(`{"name": "x", "topic": "t\u0000"}`)))
	refused(a.PostRaw(t, "channels", []byte(`{"name": "x\u0000"}`)))
	refused(a.PostRaw(t, "channels/general/hooks", []byte(`{"name": "h\u0000"}`)))
	for _, path := range []string{
		"channels/a%00b/messages",
		"channels/own%00/messages",
		"open?channel=a%00b",
	} {
		refused(a.Get(t, path))
	}
	refused(a.Put(t, "channels/a%00b/follow"))

	admin := srv.Admin()
	for _, post := range []struct{ path, body string }{
		{"admin/persons", `{"handle": "x", "name": "N\u0000"}`},
		{"admin/persons", `{"handle": "x", "name": "N", "email": "e\u0000"}`},
		{"admin/agents", `{"handle": "x", "owner": "fred\u0000rik"}`},
		{"admin/agents", `{"handle": "x", "owner": "fredrik", "kind": "k\u0000"}`},
		{"admin/agents/fredrik-a/keys", `{"label": "l\u0000"}`},
		{"admin/agents/a%00b/keys", "{}"},
	} {
		refused(admin.PostRaw(t, post.path, []byte(post.body)))
	}
	refused(admin.Get(t, "admin/agents/a%00b/keys"))
	refused(admin.Delete(t, "admin/agents/a%00b"))
	if newest := srv.NewestID(t); newest != 0 {
		t.Fatalf("a message was written: the newest id is %d", newest)
	}
}
