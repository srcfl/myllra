package oauthbroker

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

func TestSessionCookieIsReadAsTheRustBuildReadIt(t *testing.T) {
	for _, c := range []struct {
		headers []string
		want    string
	}{
		{[]string{"myllra_session=abc"}, "abc"},
		{[]string{"a=1; myller_session= old ; myllra_session=new"}, "old"},
		{[]string{"myllra_session=; myller_session=x"}, "x"},
		{[]string{" myllra_session = v=w "}, "v=w"},
		{[]string{"myllra_session"}, ""},
		{[]string{"other=1", "myllra_session=second"}, "second"},
		{[]string{"myllra_session=bad\x01", "myllra_session=good"}, "good"},
		{[]string{"x=é; myllra_session=skipped", "myllra_session=ok\tz"}, "ok\tz"},
		{[]string{"MYLLRA_SESSION=no"}, ""},
	} {
		h := http.Header{"Cookie": c.headers}
		got, ok := sessionToken(h)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%q: got %q %v, want %q", c.headers, got, ok, c.want)
		}
	}
}

func TestSessionCookieHeader(t *testing.T) {
	if got := sessionCookieHeader("tok", true, 43200); got != "myllra_session=tok; HttpOnly; SameSite=Lax; Path=/; Max-Age=43200; Secure" {
		t.Error(got)
	}
	if got := ClearedSessionCookie(false); got != "myllra_session=; HttpOnly; SameSite=Lax; Path=/; Max-Age=0" {
		t.Error(got)
	}
}

func TestCheckCSRF(t *testing.T) {
	s := &Session{PersonHandle: "pat", CSRF: "tok"}
	for body, want := range map[string]string{
		"csrf_token=tok":              "",
		"csrf_token=tok&csrf_token=x": "",
		"csrf_token=x&csrf_token=tok": "Invalid CSRF token.",
		"csrf_token=":                 "Missing CSRF token.",
		"other=1":                     "Missing CSRF token.",
		"csrf_token=TOK":              "Invalid CSRF token.",
	} {
		f, _ := ParseForm([]byte(body))
		err := s.CheckCSRF(f)
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", body, err)
			}
			continue
		}
		var e *apierr.Error
		if !errors.As(err, &e) || e.Status != 403 || e.Message != want {
			t.Errorf("%q: got %v, want %s", body, err, want)
		}
	}
	for _, shown := range []string{s.String(), fmt.Sprint(s), fmt.Sprintf("%v", s), s.LogValue().String()} {
		if strings.Contains(shown, "tok") {
			t.Errorf("the CSRF token shows: %s", shown)
		}
	}
}
