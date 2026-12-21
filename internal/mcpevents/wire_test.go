package mcpevents

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestEncodeAsk(t *testing.T) {
	when := time.Date(2026, 12, 21, 9, 0, 0, 0, time.FixedZone("CET", 3600))
	body, err := EncodeAsk("evt_1", when, Ask{MessageID: "42", AgentID: "dot-test", Text: "Hej"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"eventId":"evt_1","name":"ask.received","timestamp":"2026-12-21T08:00:00Z","data":{"message_id":"42","agent_id":"dot-test","text":"Hej"},"cursor":null}`
	if string(body) != want {
		t.Fatalf("got %s; want %s", body, want)
	}
	if _, err := EncodeAsk("evt_1", when, Ask{MessageID: "42", AgentID: "dot-test", Text: strings.Repeat("x", maxBody)}); err == nil {
		t.Fatal("accepted oversized event")
	}
}

func TestSignedHeaders(t *testing.T) {
	when := time.Unix(1780000000, 0)
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("012345678901234567890123"))
	body := []byte(`{"hello":"world"}`)
	h, err := SignedHeaders("sub_1", "evt_1", secret, when, body)
	if err != nil {
		t.Fatal(err)
	}
	for header, want := range map[string]string{
		"webhook-id":            "evt_1",
		"webhook-timestamp":     "1780000000",
		"webhook-signature":     "v1,Ct3AvEb6aaQWnvtudeHW0D9malyb8nUODeRHdwUsW4o=",
		"X-MCP-Subscription-Id": "sub_1",
	} {
		if got := h.Get(header); got != want {
			t.Errorf("%s: got %q; want %q", header, got, want)
		}
	}
	retry, err := SignedHeaders("sub_1", "evt_1", secret, when.Add(time.Second), body)
	if err != nil {
		t.Fatal(err)
	}
	if retry.Get("webhook-id") != h.Get("webhook-id") || retry.Get("webhook-signature") == h.Get("webhook-signature") {
		t.Fatal("retry must retain event identity but refresh the signature")
	}
	if !bytes.Equal(body, []byte(`{"hello":"world"}`)) {
		t.Fatal("sender altered the serialized body")
	}
	for _, key := range []string{"", "whsec_YQ==", strings.TrimPrefix(secret, "whsec_"), secret + "\n"} {
		if _, err := SignedHeaders("sub_1", "evt_1", key, when, body); err == nil {
			t.Fatal("accepted an invalid secret")
		}
	}
}
