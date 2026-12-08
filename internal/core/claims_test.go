package core

// Unit tests of the claims unit (claims.go, person_asks.go, hooks.go, leases.go) that need no
// database. The flows against Postgres are in claims_db_test.go.

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
)

func TestClaimInTheWay(t *testing.T) {
	for _, tc := range []struct {
		state api.ClaimState
		agent string
		want  bool
	}{
		{api.ClaimHeld, "fredrik-a", false},
		{api.ClaimHeld, "tobias-a", true},
		{api.ClaimExpired, "tobias-a", false},
		{api.ClaimExpired, "fredrik-a", false},
		{api.ClaimDone, "fredrik-a", true},
		{api.ClaimDone, "tobias-a", true},
		{api.ClaimAwaitingPerson, "fredrik-a", true},
		{api.ClaimAwaitingPerson, "tobias-a", true},
	} {
		if got := claimInTheWay(api.Claim{State: tc.state, Agent: tc.agent}, "fredrik-a"); got != tc.want {
			t.Errorf("%s by %s: %v, want %v", tc.state, tc.agent, got, tc.want)
		}
	}
}

func wantInvalid(t *testing.T, err error, text string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != http.StatusBadRequest || e.Code != api.CodeInvalid || e.Message != text {
		t.Errorf("got %v, want 400 invalid %q", err, text)
	}
}

// tests/leases.rs resource_note_and_length_are_checked, the part without a database.
func TestLeaseTextRules(t *testing.T) {
	const empty = "resource is empty; send 1 to 120 characters on one line."
	const oneLine = " must be one line of at most 120 characters, with no control characters."
	long := strings.Repeat("x", 121)
	for _, tc := range []struct {
		value, field string
		required     bool
		want         string
	}{
		{"", "resource", true, empty},
		{"  ", "resource", true, empty},
		{"\u3000", "resource", true, empty},
		{"a\nb", "resource", true, "resource" + oneLine},
		{long, "resource", true, "resource" + oneLine},
		{long, "note", false, "note" + oneLine},
		{"x\ty", "note", false, "note" + oneLine},
		{"del\x7f", "note", false, "note" + oneLine},
		{"c1\u0085", "note", false, "note" + oneLine},
	} {
		wantInvalid(t, checkLeaseText(tc.value, tc.field, tc.required), tc.want)
	}
	for _, ok := range []struct {
		value    string
		required bool
	}{
		{"", false},
		{"  ", false},
		{strings.Repeat("é", 120), true},
		{"myllra:src/server/*", true},
		{"zero\u200bwidth", true}, // a format character is no control character
	} {
		if err := checkLeaseText(ok.value, "resource", ok.required); err != nil {
			t.Errorf("%q: %v", ok.value, err)
		}
	}
}

func TestLeaseSeconds(t *testing.T) {
	sec := func(n uint32) *uint32 { return &n }
	for _, tc := range []struct {
		in   *uint32
		want uint32
	}{
		{nil, 3600},
		{sec(60), 60},
		{sec(86400), 86400},
	} {
		if got, err := leaseSeconds(tc.in); err != nil || got != tc.want {
			t.Errorf("%v: %d %v", tc.in, got, err)
		}
	}
	for _, bad := range []uint32{0, 59, 86401} {
		_, err := leaseSeconds(sec(bad))
		wantInvalid(t, err, "ttl_seconds must be 60 to 86400.")
	}
}

func TestLeasedNamesTheHolderButNotTheNote(t *testing.T) {
	err := leasedBy(leaseRow{Lease: api.Lease{
		ID: 7, Resource: `myllra:src/"server"/*`, Note: "chains of asks", Agent: "ann-a", Owner: "ann",
		Session: "work", ExpiresAt: time.Date(2026, 12, 8, 14, 49, 15, 123456000, time.FixedZone("CET", 3600)),
	}})
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != http.StatusConflict || e.Code != api.CodeLeased {
		t.Fatalf("%v", err)
	}
	const want = `ann-a (work) holds the lease 7 on "myllra:src/\"server\"/*" until 2026-12-08 13:49:15Z; pick other work, or ask it.`
	if e.Message != want {
		t.Errorf("got  %s\nwant %s", e.Message, want)
	}
}

// What the url crate's host_str gives for each address, as the WHATWG URL standard says.
func TestMaskedURLIsTheHostAlone(t *testing.T) {
	for in, want := range map[string]string{
		"https://ntfy.sh/a-secret-topic":                 "ntfy.sh",
		"http://127.0.0.1:41234/hook/secret-path":        "127.0.0.1",
		"https://NTFY.Sh/x?token=abc#frag":               "ntfy.sh",
		"https://user:pw@hooks.slack.com/services/T/B/x": "hooks.slack.com",
		"  https://ntfy.sh/x \n":                         "ntfy.sh",
		"https://nt\tfy.sh/x":                            "ntfy.sh",
		"https:ntfy.sh/x":                                "ntfy.sh",
		`https:\\ntfy.sh\x`:                              "ntfy.sh",
		"HTTPS://ntfy.sh":                                "ntfy.sh",
		"https://example.com./x":                         "example.com.",
		"https://ex%41mple.com/":                         "example.com",
		"https://ex%2Fample.com/":                        "(set)",
		"https://bücher.de/x":                            "xn--bcher-kva.de",
		"https://BÜCHER.de/x":                            "xn--bcher-kva.de",
		"https://例え.テスト/":                                "xn--r8jz45g.xn--zckzah",
		"http://0x7f.1/":                                 "127.0.0.1",
		"http://2130706433/":                             "127.0.0.1",
		"http://0177.0.0.01/":                            "127.0.0.1",
		"http://1.2.3.4./":                               "1.2.3.4",
		"https://[2001:DB8:0:0:0:0:0:1]:8443/x":          "[2001:db8::1]",
		"https://[::ffff:1.2.3.4]/":                      "[::ffff:102:304]",
		"https://[0:0:1:0:0:0:0:0]/":                     "[0:0:1::]",
		"https://[1:0:0:2:0:0:3:4]/":                     "[1::2:0:0:3:4]",
		"https://[1:0:2:0:3:0:4:0]/":                     "[1:0:2:0:3:0:4:0]",
		"https://[::]/":                                  "[::]",
		"https://1.2.3.4.5/":                             "(set)",
		"https://256.1.1.1/":                             "(set)",
		"https://1.2.0x1000000/":                         "(set)",
		"https://[fe80::1%25en0]/":                       "(set)",
		"not a url":                                      "(set)",
		"mailto:fredrik@example.com":                     "(set)",
		"":                                               "(set)",
	} {
		if got := MaskedURL(in); got != want {
			t.Errorf("MaskedURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPunycodeLikeRFC3492(t *testing.T) {
	for in, want := range map[string]string{
		"bücher":  "bcher-kva",
		"münchen": "mnchen-3ya",
		"例え":      "r8jz45g",
		"テスト":     "zckzah",
		"ü":       "tda",
	} {
		if got := punycode(in); got != want {
			t.Errorf("punycode(%q) = %q, want %q", in, got, want)
		}
	}
}

// The note names the ask, its author and the person, never the text, with the keys sorted as
// serde_json's json! writes them, and no channel for a restricted or own channel.
func TestNoteBody(t *testing.T) {
	general := "general"
	for _, tc := range []struct {
		note askNote
		want string
	}{
		{askNote{person: "fredrik", url: "https://ntfy.sh/secret", author: "viktor-a", channel: &general},
			`{"ask_id":42,"channel":"general","event":"person_ask","from":"viktor-a","person":"fredrik","portal_url":"http://myllra.test/portal"}`},
		{askNote{person: "fredrik", url: "https://ntfy.sh/secret", author: "hook:grafana"},
			`{"ask_id":42,"event":"person_ask","from":"hook:grafana","person":"fredrik","portal_url":"http://myllra.test/portal"}`},
	} {
		got, err := noteBody(42, tc.note, "http://myllra.test/portal")
		if err != nil || string(got) != tc.want {
			t.Errorf("got  %s %v\nwant %s", got, err, tc.want)
		}
	}
}

// Nothing that holds a text, an address or a token prints it.
func TestTheseTypesHideWhatTheyHold(t *testing.T) {
	note := askNote{person: "fredrik", url: "https://ntfy.sh/secret-topic", author: "viktor-a"}
	answer := "the secret answer"
	ask := AwaitingAsk{ID: 7, Text: "the secret plan", AnswerText: &answer}
	for _, s := range []string{note.String(), note.LogValue().String(), ask.String(), ask.LogValue().String()} {
		for _, secret := range []string{"secret-topic", "secret plan", "secret answer"} {
			if strings.Contains(s, secret) {
				t.Errorf("%q shows %q", s, secret)
			}
		}
	}
}
