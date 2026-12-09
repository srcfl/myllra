package mcp

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func checkOrigin(t *testing.T, public string, allowed []string, origin ...string) bool {
	t.Helper()
	h := http.Header{}
	for _, o := range origin {
		h.Add("Origin", o)
	}
	var err error
	if e := newOriginPolicy(public, allowed).check(h); e != nil {
		err = e
	}
	return err == nil
}

// http.rs: origin_validation_allows_same_or_configured_or_loopback_only
func TestOriginValidationAllowsSameOrConfiguredOrLoopbackOnly(t *testing.T) {
	public, allowed := "https://myllra.example.com", []string{"https://claude.ai"}
	if !checkOrigin(t, public, allowed) {
		t.Error("no Origin")
	}
	if !checkOrigin(t, public, allowed, "https://myllra.example.com") {
		t.Error("the server's own origin")
	}
	if !checkOrigin(t, public, allowed, "https://claude.ai") {
		t.Error("an allowed origin")
	}
	if checkOrigin(t, public, allowed, "https://evil.example") {
		t.Error("evil.example")
	}
	loopback := "http://127.0.0.1:4197"
	if !checkOrigin(t, loopback, nil, "http://localhost:3000") {
		t.Error("loopback to loopback")
	}
	if checkOrigin(t, loopback, nil, "https://evil.example") {
		t.Error("evil.example to loopback")
	}
	// The first Origin counts.
	if checkOrigin(t, public, allowed, "https://evil.example", "https://claude.ai") {
		t.Error("a second Origin counted")
	}
}

// An Origin longer than any real one is refused before it is parsed: a host of percent-encoded
// non-ASCII is punycoded in time that grows with its square, so a long one cost seconds of CPU.
func TestALongOriginIsRefusedUnparsed(t *testing.T) {
	public := "https://myllra.example.com"
	allowed := []string{"https://claude.ai"}
	host := "a" + strings.Repeat("%F0%90%80%80", 40_000) + ".example"
	start := time.Now()
	if checkOrigin(t, public, allowed, "https://"+host) {
		t.Error("a long Origin passed")
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("refusing a long Origin took %s", took)
	}
	// One just under the cap is still read and judged as before.
	fits := "https://" + strings.Repeat("a", maxOriginBytes-len("https://.claude.ai")) + ".claude.ai"
	if len(fits) > maxOriginBytes || checkOrigin(t, public, allowed, fits) {
		t.Errorf("an Origin of %d bytes, not allowed, passed", len(fits))
	}
	if !checkOrigin(t, public, allowed, "https://claude.ai") {
		t.Error("an allowed origin is refused")
	}
}

func TestTheOriginIsCheckedAsTheRustBuildDid(t *testing.T) {
	o := loadOracle(t)
	for _, c := range o.Origin {
		origin := unhex(t, c.OriginHex)
		t.Run(strconv.Quote(origin), func(t *testing.T) {
			var got []byte
			for _, public := range o.OriginPublics {
				for _, allowed := range o.OriginAllowed {
					h := http.Header{}
					if !c.Absent {
						h.Set("Origin", origin)
					}
					letter := byte('+')
					switch err := newOriginPolicy(public, allowed).check(h); {
					case err == nil:
					case err.Message == "Forbidden Origin header." && err.Status == http.StatusForbidden:
						letter = 'F'
					case err.Message == "Origin not allowed for /mcp." && err.Status == http.StatusForbidden:
						letter = 'N'
					default:
						t.Fatalf("%s %v: %+v", public, allowed, err)
					}
					got = append(got, letter)
				}
			}
			if string(got) != c.Results {
				t.Errorf("got  %s\nwant %s\n(each public URL of %q against each list of %q)", got, c.Results, o.OriginPublics, o.OriginAllowed)
			}
		})
	}
}

func TestAnOriginIsSerializedAsTheURLStandardSays(t *testing.T) {
	for input, want := range map[string]string{
		"https://myllra.example.com":           "https://myllra.example.com",
		"HTTPS://MYLLRA.example.com:443/x?y#z": "https://myllra.example.com",
		"https://myllra.example.com:8443":      "https://myllra.example.com:8443",
		"http://127.1":                         "http://127.0.0.1",
		"http://0x7f.0.0.1":                    "http://127.0.0.1",
		"http://0177.0.0.1":                    "http://127.0.0.1",
		"http://2130706433":                    "http://127.0.0.1",
		"http://127.0.0.1.":                    "http://127.0.0.1",
		"http://[0:0:0:0:0:0:0:1]:3000":        "http://[::1]:3000",
		"http://[1:0:0:2:0:0:0:3]":             "http://[1:0:0:2::3]",
		"http://[::ffff:127.0.0.1]":            "http://[::ffff:7f00:1]",
		"http://[1:2:3:4:5:6:7:8]":             "http://[1:2:3:4:5:6:7:8]",
		"http://[1:0:2:3:4:5:6:7]":             "http://[1:0:2:3:4:5:6:7]",
		"https://bücher.example":               "https://xn--bcher-kva.example",
		"https://BÜCHER.example":               "https://xn--bcher-kva.example",
		"https:\\\\myllra.example.com":         "https://myllra.example.com",
		"https:myllra.example.com":             "https://myllra.example.com",
		" \thttps://a\tb.example\n ":           "https://ab.example",
		"ws://h:80":                            "ws://h",
		"ftp://h:21":                           "ftp://h",
		"blob:https://claude.ai/uuid":          "https://claude.ai",
		"https://user:pw@myllra.example.com":   "https://myllra.example.com",
	} {
		got, ok := parseWebURL(input)
		if !ok || got.origin != want {
			t.Errorf("%q: %q %v, want %q", input, got.origin, ok, want)
		}
	}
	// Opaque origins: they parse, but serialize as "null" and match nothing.
	for _, input := range []string{"file:///etc/passwd", "chrome-extension://abc", "foo:localhost", "blob:ws://claude.ai/x", "null-ish:x"} {
		got, ok := parseWebURL(input)
		if !ok || got.origin != "null" {
			t.Errorf("%q: %q %v, want null", input, got.origin, ok)
		}
	}
	for _, input := range []string{
		"", "null", "not a url", "http://", "http:", "http://:80", "http://256.0.0.1", "http://1.2.3.4.5",
		"http://[::1", "http://[:::1]", "http://[1::2::3]", "http://example.com:65536", "http://exa mple.com",
		"http://exa<mple.com", "https://user@", "1http://x", "foo://user@", "foo://:80",
	} {
		if got, ok := parseWebURL(input); ok {
			t.Errorf("%q parsed as %q", input, got.origin)
		}
	}
}

func TestPunycodeIsRFC3492s(t *testing.T) {
	// The examples of RFC 3492, section 7.1, lowercased as IDNA lowercases a label first.
	for label, want := range map[string]string{
		"bücher":            "bcher-kva",
		"ليهمابتكلموشعربي؟": "egbpdaj6bu4bxfgehfvwxn",
		"他们为什么不说中文":         "ihqwcrb4cv8a8dqg056pqjye",
		"почемужеонинеговорятпорусски": "b1abfaaepdrnnbgefbadotcwatmq2g4l",
		"3年b組金八先生": "3b-ww4c5e180e575a65lsy2b",
		"ü":        "tda",
	} {
		got, ok := punycode([]rune(label))
		if !ok || got != want {
			t.Errorf("%s: %q, want %q", label, got, want)
		}
	}
}
