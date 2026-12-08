package oauthbroker

import (
	"errors"
	"slices"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

// A form reads as reqwest::Url::parse("http://localhost/?" + body).query_pairs() read it.
func TestFormParsesAsQueryPairsDo(t *testing.T) {
	for body, want := range map[string]Form{
		"a=1&b=2+3":            {{"a", "1"}, {"b", "2 3"}},
		"c=%41%zz%4&&d&=e&f==": {{"c", "A%zz%4"}, {"d", ""}, {"", "e"}, {"f", "="}},
		"x=%FF%C3":             {{"x", "��"}},
		"x=%F0%9F%98":          {{"x", "�"}},
		"a=1#frag&b=2":         {{"a", "1"}},
		"a=1\t2\n&b=\r3":       {{"a", "12"}, {"b", "3"}},
		"a=1 \x01":             {{"a", "1"}},
		" a=1":                 {{" a", "1"}},
		"é=ü&%C3%A9=x":         {{"é", "ü"}, {"é", "x"}},
		"":                     nil,
	} {
		got, err := ParseForm([]byte(body))
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
}

func TestFormRefusesNonUTF8(t *testing.T) {
	_, err := ParseForm([]byte{'a', '=', 0xff})
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != 400 || e.Message != "Form body must be UTF-8 text." {
		t.Errorf("got %v", err)
	}
}

func TestFormLookups(t *testing.T) {
	f, _ := ParseForm([]byte("scopes=read&x=1&scopes=+write+&x=2&flag"))
	if v, ok := f.Get("x"); !ok || v != "1" {
		t.Errorf("Get: %q %v", v, ok)
	}
	if _, ok := f.Get("nope"); ok {
		t.Error("Get found nope")
	}
	if !f.Has("flag") || f.Has("nope") {
		t.Error("Has")
	}
	if got := f.All("scopes"); !slices.Equal(got, []string{"read", " write "}) {
		t.Errorf("All: %q", got)
	}
}

// form_urlencoded::byte_serialize.
func TestFormEncode(t *testing.T) {
	if got, want := formEncode("a b&c=d/é*-._~+"), "a+b%26c%3Dd%2F%C3%A9*-._%7E%2B"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
