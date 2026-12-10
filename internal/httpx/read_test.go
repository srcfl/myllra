package httpx

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
)

func post(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/channels/own/messages", strings.NewReader(body))
}

func wantError(t *testing.T, err error, status int, code, message string) {
	t.Helper()
	e, ok := errors.AsType[*apierr.Error](err)
	if !ok {
		t.Fatalf("got %v (%T), want an *apierr.Error", err, err)
	}
	if e.Status != status || e.Code != code || (message != "" && e.Message != message) {
		t.Fatalf("got %d %s %q\nwant %d %s %q", e.Status, e.Code, e.Message, status, code, message)
	}
}

// errors.rs: a_body_over_64_kib_is_413. axum's DefaultBodyLimit lets exactly 64 KiB through.
func TestBodyLimit(t *testing.T) {
	body, err := ReadBody(post(strings.Repeat("a", MaxBodyBytes)))
	if err != nil || len(body) != MaxBodyBytes {
		t.Fatal(len(body), err)
	}
	_, err = ReadBody(post(strings.Repeat("a", MaxBodyBytes+1)))
	wantError(t, err, 413, "too_large", "The body is larger than 64 KiB; send less.")

	var p api.PostRequest
	err = ReadJSON(post(`{"text":"`+strings.Repeat("a", 70*1024)+`"}`), &p)
	wantError(t, err, 413, "too_large", "")

	// A body already capped by http.MaxBytesReader counts as too large too.
	r := post(strings.Repeat("a", 100))
	r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, 10)
	_, err = ReadBody(r)
	wantError(t, err, 413, "too_large", "")
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingBody) Close() error             { return nil }

func TestUnreadableBody(t *testing.T) {
	r := post("")
	r.Body = failingBody{}
	_, err := ReadBody(r)
	wantError(t, err, 400, "invalid", "The body could not be read; send it again.")

	r = httptest.NewRequest(http.MethodPost, "/", nil)
	if body, err := ReadBody(r); err != nil || len(body) != 0 {
		t.Fatal(body, err)
	}
}

// The texts extract.rs gives, with serde_json's inside (the cases of errors.rs and messages.rs).
func TestReadJSONTexts(t *testing.T) {
	for body, want := range map[string]string{
		"{not json":                 "The body is not the JSON this route takes (key must be a string at line 1 column 2); fix it and send again.",
		"":                          "The body is not the JSON this route takes (EOF while parsing a value at line 1 column 0); fix it and send again.",
		"[]":                        "The body is not the JSON this route takes (invalid length 0, expected struct PostRequest with 7 elements at line 1 column 2); fix it and send again.",
		`{"text": 5}`:               "The body is not the JSON this route takes (invalid type: integer `5`, expected a string at line 1 column 10); fix it and send again.",
		`{}`:                        "The body is not the JSON this route takes (missing field `text` at line 1 column 2); fix it and send again.",
		`{"text":"hi"} {"text":""}`: "The body is not the JSON this route takes (trailing characters at line 1 column 15); fix it and send again.",
	} {
		var p api.PostRequest
		wantError(t, ReadJSON(post(body), &p), 400, "invalid", want)
	}

	var p api.PostRequest
	if err := ReadJSON(post(`{"text":"hi","reply_to":7,"unknown":[1]}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Text != "hi" || p.ReplyTo == nil || *p.ReplyTo != 7 {
		t.Fatalf("%+v", p)
	}
}

// OptionalJson: a body of nothing but ASCII whitespace is T::default(); anything else is JSON.
func TestReadOptionalJSON(t *testing.T) {
	for _, body := range []string{"", " ", "\r\n\t\f "} {
		c := api.ClaimRequest{TTLSeconds: new(uint32)}
		if err := ReadOptionalJSON(post(body), &c); err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if c.TTLSeconds != nil {
			t.Fatalf("%q: not reset: %+v", body, c)
		}
	}
	// The vertical tab is no ASCII whitespace to Rust, nor JSON whitespace.
	var c api.ClaimRequest
	wantError(t, ReadOptionalJSON(post("\v"), &c), 400, "invalid",
		"The body is not the JSON this route takes (expected value at line 1 column 1); fix it and send again.")
	wantError(t, ReadOptionalJSON(post(`{"ttl_seconds":-1}`), &c), 400, "invalid",
		"The body is not the JSON this route takes (invalid value: integer `-1`, expected u32 at line 1 column 17); fix it and send again.")
	if err := ReadOptionalJSON(post(`{"ttl_seconds":60}`), &c); err != nil || *c.TTLSeconds != 60 {
		t.Fatal(c, err)
	}
	if err := ReadOptionalJSON(post(""), c); err == nil {
		t.Fatal("a non-pointer must fail")
	}
}

// errors.rs: a_path_or_query_value_of_the_wrong_type_is_400.
func TestReadQueryTexts(t *testing.T) {
	get := func(target string) *http.Request { return httptest.NewRequest(http.MethodGet, target, nil) }

	var w api.WaitQuery
	wantError(t, ReadQuery(get("/v1/wait?timeout=soon"), &w), 400, "invalid",
		"The query string does not fit this route (Failed to deserialize query string: timeout: invalid digit found in string); fix it and send again.")
	var rq api.ReadQuery
	wantError(t, ReadQuery(get("/v1/channels/own/messages?limit=-1"), &rq), 400, "invalid",
		"The query string does not fit this route (Failed to deserialize query string: limit: invalid digit found in string); fix it and send again.")
	var route api.RouteQuery
	wantError(t, ReadQuery(get("/v1/route"), &route), 400, "invalid",
		"The query string does not fit this route (Failed to deserialize query string: missing field `to`); fix it and send again.")

	if err := ReadQuery(get("/v1/wait?timeout=5&ack=true&limit=3&other=x"), &w); err != nil {
		t.Fatal(err)
	}
	if w.Timeout == nil || *w.Timeout != 5 || w.Ack == nil || !*w.Ack || w.Limit == nil || *w.Limit != 3 {
		t.Fatalf("%+v", w)
	}
	var open api.OpenQuery
	if err := ReadQuery(get("/v1/open?channel=a+b%2Fc"), &open); err != nil || open.Channel == nil || *open.Channel != "a b/c" {
		t.Fatal(open, err)
	}
}

// The router hands over each path value percent-decoded; PathString and PathInt64 do not decode
// it again, so a value that is still encoded after that is read as it stands.
func TestPathValues(t *testing.T) {
	with := func(value string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/messages/x", nil)
		r.SetPathValue("id", value)
		return r
	}
	for value, want := range map[string]int64{
		"42": 42, "+7": 7, "-3": -3, "9223372036854775807": 9223372036854775807,
	} {
		if got, err := PathInt64(with(value), "id"); err != nil || got != want {
			t.Errorf("%q: %d %v", value, got, err)
		}
	}
	// %31 and %34%32 are what the router hands over for /messages/%2531 and /messages/%2534%2532.
	for _, value := range []string{"abc", "", "4 2", "9223372036854775808", "0x10", "1.0", "%ZZ", "\xff", "%31", "%34%32"} {
		_, err := PathInt64(with(value), "id")
		wantError(t, err, 400, "invalid", "A value in the path has the wrong type; check the id.")
	}
	for _, value := range []string{"a b/c+d", "%41", "å"} {
		if s, err := PathString(with(value), "id"); err != nil || s != value {
			t.Errorf("%q: %q %v", value, s, err)
		}
	}
	for _, value := range []string{"\xc3\x28", "\xff"} {
		_, err := PathString(with(value), "id")
		wantError(t, err, 400, "invalid", "A value in the path has the wrong type; check the id.")
	}
}
