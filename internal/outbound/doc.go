// Package outbound is the webhook delivery worker (src/server/outgoing.rs, the task half): it
// leases due webhooks, posts each session's messages with both signature header sets (the
// Myllra- names and the legacy Myller- ones, plus X-Hub-Signature-256), moves the cursor only
// after a 2xx, and backs off on failure.
package outbound
