// Package push turns what Myllra posts to a webhook into Web Push notes for one browser.
//
// It keeps nothing. A device's push subscription and what its person wants to hear of are sealed
// into a token (Keys.Seal), which Myllra stores as the webhook's Authorization header and sends
// back with every post. The webhook's secret is derived from that token, so a post's signature can
// be checked without a store too.
//
// Myllra decides who gets a message and tries again what fails (SPEC.md, "Webhooks"). What is left
// here is to open the token (Keys.Open), choose and word the notes (Compose), encrypt each for its
// browser (RFC 8291), say who sends it (VAPID, RFC 8292) and hand it to the push service (Sender).
package push
