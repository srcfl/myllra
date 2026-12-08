package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"hash"
	"strconv"
)

// WebhookSignature is the Myllra-Signature of a webhook post: `sha256=` and the lowercase hex
// HMAC-SHA256, keyed with the webhook's secret as text, of the Myllra-Timestamp value, a dot,
// and the body.
func WebhookSignature(secret string, timestamp int64, body []byte) string {
	return "sha256=" + signed(sha256.New, secret, timestamp, body)
}

// WebhookHubSignature is the GitHub / Grok Bot compatible X-Hub-Signature-256: `sha256=` and the
// lowercase hex HMAC-SHA256 of the raw body keyed with the webhook's secret.
func WebhookHubSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// WebhookSignature512 is the Myllra-Signature-512 of a webhook post: `sha512=` and the lowercase
// hex HMAC-SHA512, keyed with the webhook's secret as text, of the Myllra-Timestamp value, a dot,
// and the body.
func WebhookSignature512(secret string, timestamp int64, body []byte) string {
	return "sha512=" + signed(sha512.New, secret, timestamp, body)
}

func signed(h func() hash.Hash, secret string, timestamp int64, body []byte) string {
	mac := hmac.New(h, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
