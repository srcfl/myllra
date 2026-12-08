package oauthbroker

import (
	"slices"
	"testing"
)

// What rust-url (2.5) makes of each address, as reqwest::Url::parse and to_string do.
func TestWebURLParsesAndSerializesAsRustURLDoes(t *testing.T) {
	for in, want := range map[string]string{
		"https://claude.ai/api/mcp/auth_callback": "https://claude.ai/api/mcp/auth_callback",
		"HTTPS://Example.COM/Path":                "https://example.com/Path",
		"https://example.com":                     "https://example.com/",
		"https://example.com:443/":                "https://example.com/",
		"https://example.com:8443":                "https://example.com:8443/",
		"http://127.0.0.1:80/x":                   "http://127.0.0.1/x",
		"ws://x:80/":                              "ws://x/",
		"http://LOCALHOST:8080/cb":                "http://localhost:8080/cb",
		"http://[::1]:9000/cb":                    "http://[::1]:9000/cb",
		"http://[0:0::1]/":                        "http://[::1]/",
		"http://[::ffff:1.2.3.4]/":                "http://[::ffff:102:304]/",
		"http://0x7f.1/":                          "http://127.0.0.1/",
		"http://2130706433/":                      "http://127.0.0.1/",
		"https://example.com/a/./b/../c":          "https://example.com/a/c",
		"https://example.com/%2e%2E/x":            "https://example.com/x",
		"https://example.com/a/..":                "https://example.com/",
		`https://example.com\a\b`:                 "https://example.com/a/b",
		"https:example.com":                       "https://example.com/",
		"https://example.com/a b?c d#e f":         "https://example.com/a%20b?c%20d#e%20f",
		"https://example.com/?q='x'":              "https://example.com/?q=%27x%27",
		"web+x://h/?q='x'":                        "web+x://h/?q='x'",
		"https://example.com/<{^}>`":              "https://example.com/%3C%7B%5E%7D%3E%60",
		"https://ex.com/é?é#é":                    "https://ex.com/%C3%A9?%C3%A9#%C3%A9",
		" \t https://ex\nample.com/ \x01":         "https://example.com/",
		"http://user:pa ss@host/":                 "http://user:pa%20ss@host/",
		"http://u:@host/":                         "http://u@host/",
		"http://a@b@host/":                        "http://a%40b@host/",
		"https://bücher.example/":                 "https://xn--bcher-kva.example/",
		"https://EXAMPLE.com./":                   "https://example.com./",
		"file:///tmp/x":                           "file:///tmp/x",
		"file://LOCALHOST/tmp":                    "file:///tmp",
		"javascript:alert(1)":                     "javascript:alert(1)",
		"mailto:a@b":                              "mailto:a@b",
		"web+demo://host/p":                       "web+demo://host/p",
		"web+demo:/.//p":                          "web+demo:/.//p",
		"myllra-cli:/callback":                    "myllra-cli:/callback",
		"non-spec://H%41/x":                       "non-spec://H%41/x",
	} {
		u, ok := parseWebURL(in)
		if !ok {
			t.Errorf("%q did not parse", in)
			continue
		}
		if got := u.String(); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestWebURLRefusesWhatRustURLRefuses(t *testing.T) {
	for _, in := range []string{
		"not a url",
		"",
		"https://",
		"https://example.com:99999/",
		"https://exa mple.com/",
		"https://ex%41mple.com:x/",
		"http://1.2.3.4.5/",
		"http://256.0.0.1/",
		"http://[::1/",
		"http://[1:2:3:4:5:6:7:8:9]/",
		"https://a<b/",
		"//no-scheme/",
		"1http://x/",
	} {
		if u, ok := parseWebURL(in); ok {
			t.Errorf("%q parsed as %q", in, u.String())
		}
	}
}

func TestWebURLParts(t *testing.T) {
	u, ok := parseWebURL("https://User:Pw@Host.example:8443/a/b?x=1#f")
	if !ok {
		t.Fatal("did not parse")
	}
	if u.scheme != "https" || u.username != "User" || u.password != "Pw" || u.host != "host.example" ||
		u.port != 8443 || u.path() != "/a/b" || *u.query != "x=1" || *u.fragment != "f" {
		t.Errorf("%+v", u)
	}
	if u.portOrKnownDefault() != 8443 {
		t.Error(u.portOrKnownDefault())
	}
	d, _ := parseWebURL("https://h/")
	if d.port != -1 || d.portOrKnownDefault() != 443 || d.query != nil || d.fragment != nil {
		t.Errorf("%+v", d)
	}
	e, _ := parseWebURL("https://h/?#")
	if e.query == nil || *e.query != "" || e.fragment == nil || *e.fragment != "" {
		t.Errorf("%+v", e)
	}
}

func TestWebURLOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://claude.ai/api/mcp/auth_callback": "https://claude.ai",
		"http://127.0.0.1:44444/callback":         "http://127.0.0.1:44444",
		"https://a.example:443/x":                 "https://a.example",
		"http://[::1]:9000/cb":                    "http://[::1]:9000",
		"ftp://f.example:21/":                     "ftp://f.example",
		"blob:https://a.example:8443/uuid":        "https://a.example:8443",
	} {
		u, _ := parseWebURL(in)
		if got, ok := u.origin(); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"javascript:alert(1)", "file:///x", "web+demo://h/", "blob:javascript:x", "myllra-cli:/cb"} {
		u, _ := parseWebURL(in)
		if got, ok := u.origin(); ok {
			t.Errorf("%q has the tuple origin %q", in, got)
		}
	}
}

// query_pairs_mut().append_pair, as the redirects to Google and back to the client use it.
func TestWebURLAppendPairs(t *testing.T) {
	for _, c := range []struct {
		in    string
		pairs [][2]string
		want  string
	}{
		{"https://a.example/cb", [][2]string{{"code", "x"}}, "https://a.example/cb?code=x"},
		{"https://a.example/cb?", [][2]string{{"code", "x"}}, "https://a.example/cb?code=x"},
		{"https://a.example/cb?x=1", [][2]string{{"code", "a b&c"}, {"state", "é/~*"}},
			"https://a.example/cb?x=1&code=a+b%26c&state=%C3%A9%2F%7E*"},
		{"http://127.0.0.1:4/cb?x='1'", [][2]string{{"e", "it's"}}, "http://127.0.0.1:4/cb?x=%271%27&e=it%27s"},
	} {
		u, ok := parseWebURL(c.in)
		if !ok {
			t.Fatalf("%q did not parse", c.in)
		}
		u.appendPairs(c.pairs...)
		if got := u.String(); got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPunycode(t *testing.T) {
	for in, want := range map[string]string{
		"bücher":        "xn--bcher-kva",
		"münchen":       "xn--mnchen-3ya",
		"правда":        "xn--80aafi6cg",
		"例え":            "xn--r8jz45g",
		"ascii":         "ascii",
		"ＦＵＬＬ":          "full",
		"xn--bcher-kva": "xn--bcher-kva",
	} {
		got, ok := domainToASCII([]byte(in))
		if !ok || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestPercentDecode(t *testing.T) {
	if got := string(percentDecode("a%41%4a%zz%")); got != "aAJ%zz%" {
		t.Errorf("got %q", got)
	}
	if got := percentEncode("a b/é", encodePath); got != "a%20b/%C3%A9" {
		t.Errorf("got %q", got)
	}
	if !slices.Equal(percentDecode(""), []byte{}) && len(percentDecode("")) != 0 {
		t.Error("empty")
	}
}
