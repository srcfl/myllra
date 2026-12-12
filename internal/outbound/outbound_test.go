package outbound

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// outgoing.rs tests::only_an_open_ask_meant_for_the_agent_wakes_it.
func TestOnlyAnOpenAskMeantForTheAgentWakesIt(t *testing.T) {
	m := api.Message{ID: 7, Ask: true, Why: []api.Why{api.WhyFollow, api.WhyMention}}
	if !Wakes(&m) {
		t.Error("a mention")
	}
	m.Why = []api.Why{api.WhyFollow}
	if Wakes(&m) {
		t.Error("a follow only")
	}
	for _, why := range []api.Why{api.WhyOwn, api.WhySkill, api.WhyReply} {
		m.Why = []api.Why{why}
		if !Wakes(&m) {
			t.Errorf("%s", why)
		}
	}
	m.Claim = &api.Claim{}
	if Wakes(&m) {
		t.Error("a claimed ask")
	}
	m.Claim = nil
	m.Redacted = true
	if Wakes(&m) {
		t.Error("a redacted ask")
	}
	m.Redacted = false
	person := "alice"
	m.AckedBy = &person
	if Wakes(&m) {
		t.Error("an ask closed by its person without a claim")
	}
	m.AckedBy = nil
	m.Ask = false
	if Wakes(&m) {
		t.Error("no ask")
	}
}

// outgoing.rs tests::the_pause_doubles_up_to_a_quarter_hour.
func TestThePauseDoublesUpToAQuarterHour(t *testing.T) {
	var secs []int64
	for n := uint32(1); n <= 10; n++ {
		secs = append(secs, int64(PauseAfter(n)/time.Second))
	}
	if !slices.Equal(secs, []int64{5, 10, 20, 40, 80, 160, 320, 640, 900, 900}) {
		t.Errorf("pauses %v", secs)
	}
	if PauseAfter(0) != 5*time.Second {
		t.Errorf("after 0: %v", PauseAfter(0))
	}
	if PauseAfter(^uint32(0)) != MaxPause {
		t.Errorf("after the most: %v", PauseAfter(^uint32(0)))
	}
}

// outgoing.rs tests::signature_is_hmac_sha256_of_time_dot_body.
func TestSignatureIsHMACSHA256OfTimeDotBody(t *testing.T) {
	// printf '%s' '1700000000.{"messages":[]}' | openssl dgst -sha256 -hmac 'myllra_wh_test'
	body := []byte(`{"messages":[]}`)
	if got := api.WebhookSignature("myllra_wh_test", 1_700_000_000, body); got != "sha256=426ab247f82fab5e9b329ae56aa7d6b25e64ba69c3036b0a2da0759937bb16fa" {
		t.Errorf("signature %s", got)
	}
	if api.WebhookSignature("myllra_wh_test", 1_700_000_001, body) == api.WebhookSignature("myllra_wh_test", 1_700_000_000, body) {
		t.Error("the time is not signed")
	}
}

// A post carries the signatures under both names, and GitHub's.
func TestAPostIsSignedUnderEveryName(t *testing.T) {
	h := http.Header{}
	body := []byte(`{"messages":[]}`)
	sign(h, 42, "myllra_wh_test", 1_700_000_000, body)
	want := map[string]string{
		"Content-Type":         "application/json",
		"Myllra-Webhook":       "42",
		"Myllra-Timestamp":     "1700000000",
		"Myllra-Signature":     api.WebhookSignature("myllra_wh_test", 1_700_000_000, body),
		"Myllra-Signature-512": api.WebhookSignature512("myllra_wh_test", 1_700_000_000, body),
		"Myller-Webhook":       "42",
		"Myller-Timestamp":     "1700000000",
		"Myller-Signature":     api.WebhookSignature("myllra_wh_test", 1_700_000_000, body),
		"Myller-Signature-512": api.WebhookSignature512("myllra_wh_test", 1_700_000_000, body),
		"X-Hub-Signature-256":  api.WebhookHubSignature("myllra_wh_test", body),
	}
	for name, value := range want {
		if got := h.Values(name); len(got) != 1 || got[0] != value {
			t.Errorf("%s: %v, want %s", name, got, value)
		}
	}
	if len(h) != len(want) {
		t.Errorf("%d headers, want %d: %v", len(h), len(want), h)
	}
}
