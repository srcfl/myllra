package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// legacy_tests::old_prefixes_still_match
func TestOldPrefixesStillMatch(t *testing.T) {
	if !HasPrefix("myllra_sk_abc", AgentKeyPrefix) || !HasPrefix("myller_sk_abc", AgentKeyPrefix) {
		t.Fatal("agent key prefixes")
	}
	if HasPrefix("myller_in_abc", AgentKeyPrefix) {
		t.Fatal("hook prefix matched agent key prefix")
	}
	if !HasPrefix("myller_wh_abc", WebhookSecretPrefix) {
		t.Fatal("webhook prefix")
	}
	if got, ok := LegacyPrefix("myllra_oa_"); !ok || got != "myller_oa_" {
		t.Fatal(got, ok)
	}
	if _, ok := LegacyPrefix("sk-ant-"); ok {
		t.Fatal("sk-ant- has no legacy prefix")
	}
}

func lookup(m map[string]string) Lookup {
	return func(name string) (string, bool) { v, ok := m[name]; return v, ok }
}

// legacy_tests::new_env_name_wins_and_old_one_is_the_fallback
func TestNewEnvNameWinsAndOldOneIsTheFallback(t *testing.T) {
	check := func(env map[string]string, name, want string, wantOK bool) {
		t.Helper()
		got, ok := EnvWithLegacy(lookup(env), name)
		if got != want || ok != wantOK {
			t.Fatalf("%v %s: got %q %v", env, name, got, ok)
		}
	}
	check(map[string]string{"MYLLRA_URL": "new", "MYLLER_URL": "old"}, "MYLLRA_URL", "new", true)
	check(map[string]string{"MYLLER_URL": "old"}, "MYLLRA_URL", "old", true)
	check(map[string]string{"MYLLRA_URL": "", "MYLLER_URL": "old"}, "MYLLRA_URL", "old", true)
	check(map[string]string{"MYLLRA_URL": ""}, "MYLLRA_URL", "", true)
	check(map[string]string{"MYLLER_URL": "old"}, "DATABASE_URL", "", false)
	if got, ok := LegacyEnvName("MYLLRA_KEY"); !ok || got != "MYLLER_KEY" {
		t.Fatal(got)
	}
}

func TestVersionTriple(t *testing.T) {
	cases := map[string]bool{
		"0.4.0": true, "v0.4.0-rc1": true, " 1.2.3+build ": true, "0.4": false,
		"0.4.0.1": false, "a.b.c": false, "1.2.-3": false, "": false, "1..3": false,
	}
	for in, want := range cases {
		if _, _, _, ok := VersionTriple(in); ok != want {
			t.Errorf("%q: got %v", in, ok)
		}
	}
	if b, ok := IsBehind("0.9.9", "0.10.0"); !ok || !b {
		t.Fatal("0.9.9 is behind 0.10.0")
	}
	if b, ok := IsBehind("0.10.0", "0.10.0"); !ok || b {
		t.Fatal("same version is not behind")
	}
	if _, ok := IsBehind("dev", "0.10.0"); ok {
		t.Fatal("dev does not parse")
	}
}

func TestWebhookSignatures(t *testing.T) {
	body := []byte(`{"a":1}`)
	if got := WebhookSignature("myllra_wh_secret", 1700000000, body); got != "sha256=b34ac36163fe23b42719afdb2334e5bfbeb7a00665bfc33f3ca84433c4272459" {
		t.Fatal(got)
	}
	if got := WebhookSignature512("myllra_wh_secret", 1700000000, body); got != "sha512=6dfb5c064114989d7726ab1a774ad4e3e285030be74c8612c56f95a57aa16eb955233d1ed51d0e8257a1c06a6e1dc7d4cb144672001bcabbb7106a830d71f8fe" {
		t.Fatal(got)
	}
	if got := WebhookHubSignature("myllra_wh_secret", body); got != "sha256=f5c085789e5e133b14b7cb197afcd6a325c161ce6d81e44835d6aee0930511fb" {
		t.Fatal(got)
	}
}

func TestMessageWritesLikeSerde(t *testing.T) {
	org := "acme"
	m := Message{
		ID:        7,
		Channel:   "general",
		Author:    Author{Kind: AuthorAgent, Handle: "a", Name: "A <x>", Owner: "p", Session: "s", PartnerOrg: &org},
		Text:      "hi & bye",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 678_000, time.UTC),
	}
	got := string(jsonx.MustMarshal(m))
	want := `{"id":7,"channel":"general","author":{"kind":"agent","handle":"a","name":"A <x>","owner":"p","session":"s","partner_org":"acme"},"text":"hi & bye","reply_to":null,"ask":false,"mentions":[],"created_at":"2026-01-02T03:04:05.000678Z","redacted":false,"claim":null}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	sorted, _ := jsonx.MarshalSorted(m)
	wantSorted := `{"ask":false,"author":{"handle":"a","kind":"agent","name":"A <x>","owner":"p","partner_org":"acme","session":"s"},"channel":"general","claim":null,"created_at":"2026-01-02T03:04:05.000678Z","id":7,"mentions":[],"redacted":false,"reply_to":null,"text":"hi & bye"}`
	if string(sorted) != wantSorted {
		t.Fatalf("sorted got  %s\nwant %s", sorted, wantSorted)
	}
	hook := jsonx.MustMarshal(Author{Kind: AuthorHook, Name: "ci", Owner: "p"})
	if string(hook) != `{"kind":"hook","name":"ci","owner":"p"}` {
		t.Fatal(string(hook))
	}
}

func TestUnknownWordsReadAsUnknown(t *testing.T) {
	var m Message
	in := `{"id":1,"channel":"c","author":{"kind":"robot","x":1},"text":"","reply_to":null,"ask":true,"mentions":[],"created_at":"2026-01-02T03:04:05Z","redacted":false,"claim":null,"why":["own","telepathy"],"gate_status":"vaporised"}`
	if err := json.Unmarshal([]byte(in), &m); err != nil {
		t.Fatal(err)
	}
	if m.Author.Kind != AuthorUnknown || m.Why[1] != WhyUnknown || *m.GateStatus != GateStatusUnknown {
		t.Fatalf("%+v", m)
	}
	if got := string(jsonx.MustMarshal(m.Author)); got != `{"kind":"unknown"}` {
		t.Fatal(got)
	}
}

func TestSerdeDefaultsThatAreNotZero(t *testing.T) {
	var e AuditEntry
	if err := json.Unmarshal([]byte(`{"id":1,"action":"a","target":"t","detail":{"b":1.0,"a":2},"created_at":"2026-01-02T03:04:05Z"}`), &e); err != nil {
		t.Fatal(err)
	}
	if e.ActorType != "unknown" || e.Detail.String() != `{"a":2,"b":1.0}` {
		t.Fatalf("%+v", e)
	}
	var p CreatePartnerRequest
	if err := json.Unmarshal([]byte(`{"org":"acme","name":"Acme"}`), &p); err != nil {
		t.Fatal(err)
	}
	if !p.Restricted {
		t.Fatal("restricted defaults to true")
	}
}

func TestFromDB(t *testing.T) {
	if RouteStatusFromDB("odd") != RouteUnroutable || RouteStatusFromDB("matched") != RouteMatched {
		t.Fatal("route status")
	}
	if GateVerdictFromDB("mask") != GateMask || GateVerdictFromDB("x") != GateVerdictUnknown {
		t.Fatal("verdict")
	}
	if GateStatusFromDB("blocked") != GateBlocked || GateStatusFromDB("") != GateStatusUnknown {
		t.Fatal("status")
	}
}
