// Package mcpevents contains the wire format for MCP Events callback delivery.
// It deliberately does not own HTTP transport or subscription authorization.
package mcpevents

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxBody = 256 << 10

// AskReceived names a directed Myllra ask routed to a subscribed agent.
const AskReceived = "ask.received"

type Ask struct {
	MessageID string `json:"message_id"`
	AgentID   string `json:"agent_id"`
	Text      string `json:"text"`
}

type event struct {
	ID        string    `json:"eventId"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	Data      Ask       `json:"data"`
	Cursor    *string   `json:"cursor"`
}

// EncodeAsk builds the bytes to persist in an outbox and reuse on every retry.
// eventID must be stable for the logical delivery; sender text is data.
func EncodeAsk(eventID string, occurredAt time.Time, ask Ask) ([]byte, error) {
	if !validID(eventID) || occurredAt.IsZero() || ask.MessageID == "" || ask.AgentID == "" {
		return nil, errors.New("MCP event needs an event ID, occurrence time, message ID, and agent ID")
	}
	body, err := json.Marshal(event{ID: eventID, Name: AskReceived, Timestamp: occurredAt.UTC(), Data: ask})
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, errors.New("MCP event body exceeds 256 KiB")
	}
	return body, nil
}

// SignedHeaders returns Standard Webhooks headers for the exact body bytes.
// Use the original event ID but the new signing time when retrying delivery.
func SignedHeaders(subscriptionID, webhookID, secret string, signedAt time.Time, body []byte) (http.Header, error) {
	if !validID(subscriptionID) || !validID(webhookID) || signedAt.IsZero() || len(body) == 0 || len(body) > maxBody {
		return nil, errors.New("invalid MCP webhook metadata or body")
	}
	encoded, ok := strings.CutPrefix(secret, "whsec_")
	if !ok || strings.ContainsAny(encoded, "\r\n") || len(encoded) > 88 {
		return nil, errors.New("invalid MCP webhook signing secret")
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) < 24 || len(key) > 64 {
		return nil, errors.New("invalid MCP webhook signing secret")
	}
	ts := strconv.FormatInt(signedAt.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(webhookID + "." + ts + "."))
	_, _ = mac.Write(body)
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("webhook-id", webhookID)
	h.Set("webhook-timestamp", ts)
	h.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	h.Set("X-MCP-Subscription-Id", subscriptionID)
	return h, nil
}

func validID(s string) bool {
	if len(s) == 0 || len(s) > 256 {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}
