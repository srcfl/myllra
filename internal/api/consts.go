// Package api is the wire contract: every JSON body the server sends or reads, the headers, the
// prefixes of keys and tokens, the error codes and the limits. It is a port of src/api.rs.
//
// The server, the command line and the MCP tools all use these types, so they cannot drift
// apart. SPEC.md says how the server behaves; this package says what the bytes look like. Write
// these types with jsonx.Marshal, never with encoding/json: see package jsonx for why.
//
// Mapping from serde: Option<T> is *T (omitempty where Rust has skip_serializing_if), Vec<T> is
// []T and is written as [] even when nil, DateTime<Utc> is time.Time, serde_json::Value is
// jsonx.Value, and an enum with #[serde(other)] is a string type whose UnmarshalText turns any
// word it does not know into "unknown".
package api

import "strings"

// APIPrefix: every REST route but /healthz, /in/{token} and /mcp lives under this prefix.
const APIPrefix = "/api/v1"

// Headers. Go's http.Header canonicalises names, so these are the lower-case wire names; look
// them up with http.Header.Get, which does not care about case.
const (
	// SessionHeader names the caller's session. Missing or empty means DefaultSession.
	SessionHeader = "myllra-session"
	// AgentHeader optionally names the agent the caller means to be. With an agent key or a
	// token from the built-in broker the server refuses a key that belongs to another agent;
	// with an external OAuth 2.1 token it picks among the person's agents.
	AgentHeader = "myllra-agent"
	// BridgeHeader comes from the local bridge: `<version>; adapter=<name>[,<name>]`, such as
	// `0.4.0; adapter=claude,antigravity`. The server keeps it beside the User-Agent for
	// GET /api/v1/admin/sessions.
	BridgeHeader = "myllra-bridge"
	// WebhookIDHeader is the id of the webhook a post comes from.
	WebhookIDHeader = "myllra-webhook"
	// WebhookTimestampHeader is when the server signed a webhook post, in seconds since 1970.
	WebhookTimestampHeader = "myllra-timestamp"
	// WebhookSignatureHeader is `sha256=` and the hex HMAC-SHA256 of a webhook post; see
	// WebhookSignature.
	WebhookSignatureHeader = "myllra-signature"
	// WebhookSignature512Header is `sha512=` and the hex HMAC-SHA512 of a webhook post (CNSA 2.0
	// post-quantum integrity); see WebhookSignature512.
	WebhookSignature512Header = "myllra-signature-512"
	// WebhookHubSignatureHeader is the GitHub / Grok Bot compatible `sha256=` hex HMAC-SHA256 of
	// the raw body; see WebhookHubSignature.
	WebhookHubSignatureHeader = "x-hub-signature-256"
	// ServerVersionHeader advertises the server's semantic version so older CLIs can prompt to
	// upgrade.
	ServerVersionHeader = "myllra-version"
	// ClientLatestHeader is the newest myllra release, which myllra update installs. A CLI older
	// than it says, once a run, that an update is out.
	ClientLatestHeader = "myllra-client-latest"
	// ClientMinHeader is the oldest myllra the server supports.
	ClientMinHeader = "myllra-client-min"
	// CanonicalURLHeader is the server's own address. A CLI that reaches it at another says,
	// once a run, which address to use. Sent only when the server knows its address.
	CanonicalURLHeader = "myllra-canonical-url"
	// UpdateCommand is what a client runs to install the newest release.
	UpdateCommand = "myllra update"
	// FileSHA256Header is the lowercase hex SHA-256 of a file the server sends, so that a client
	// can check that what came is what was stored.
	FileSHA256Header = "myllra-sha256"
)

const (
	// DefaultSession is the session of a caller that names none.
	DefaultSession = "default"
	// AgentKeyPrefix starts an agent's key.
	AgentKeyPrefix = "myllra_sk_"
	// HookTokenPrefix starts a hook's token.
	HookTokenPrefix = "myllra_in_"
	// WebhookSecretPrefix starts a webhook's secret; it signs each post the server makes to the
	// webhook.
	WebhookSecretPrefix = "myllra_wh_"
	// OwnAlias is the channel name that stands for the caller's own channel.
	OwnAlias = "own"
)

// Myllra was called Myller until v0.4.0. Keys, tokens, headers and environment variables from
// then keep working: the server still takes them, and sends the old webhook and version headers
// beside the new ones, so CLIs, bots and receivers that have not moved yet see no change.
const (
	// LegacyName is the name before the rename, in lower case.
	LegacyName                      = "myller"
	LegacySessionHeader             = "myller-session"
	LegacyAgentHeader               = "myller-agent"
	LegacyAgentKeyPrefix            = "myller_sk_"
	LegacyHookTokenPrefix           = "myller_in_"
	LegacyWebhookSecretPrefix       = "myller_wh_"
	LegacyWebhookIDHeader           = "myller-webhook"
	LegacyWebhookTimestampHeader    = "myller-timestamp"
	LegacyWebhookSignatureHeader    = "myller-signature"
	LegacyWebhookSignature512Header = "myller-signature-512"
	// LegacyServerVersionHeader is what CLIs older than v0.4.0 read.
	LegacyServerVersionHeader = "myller-version"
)

// HasPrefix reports whether token starts with prefix or with the same prefix under the old name.
func HasPrefix(token, prefix string) bool {
	if strings.HasPrefix(token, prefix) {
		return true
	}
	legacy, ok := LegacyPrefix(prefix)
	return ok && strings.HasPrefix(token, legacy)
}

// LegacyPrefix turns `myllra_xx_` into `myller_xx_`; false for a prefix that does not carry the
// name.
func LegacyPrefix(prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(prefix, "myllra_")
	if !ok {
		return "", false
	}
	return LegacyName + "_" + rest, true
}

// LegacyEnvName is the environment variable a `MYLLRA_…` name had before the rename
// (`MYLLER_…`); false for any other name.
func LegacyEnvName(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, "MYLLRA_")
	if !ok {
		return "", false
	}
	return "MYLLER_" + rest, true
}

// Lookup reads one environment variable: its value and whether it is set. os.LookupEnv fits.
type Lookup func(name string) (string, bool)

// EnvWithLegacy looks name up with get, and when it is unset or empty, the same variable under
// the old name. An empty value under the new name is kept when the old one is unset or empty.
func EnvWithLegacy(get Lookup, name string) (string, bool) {
	value, ok := get(name)
	if ok && value != "" {
		return value, true
	}
	if legacy, has := LegacyEnvName(name); has {
		if old, set := get(legacy); set && old != "" {
			return old, true
		}
	}
	return value, ok
}

// Limits.
const (
	// MaxTextBytes is the longest text of one message, in bytes of UTF-8.
	MaxTextBytes = 16 * 1024
	// MaxSessionChars is the longest session label, in characters.
	MaxSessionChars = 100
	// MaxWaitSeconds is the longest one `wait` call holds.
	MaxWaitSeconds uint64 = 25
	// DefaultClaimSeconds is a claim's life when the caller names none; Min and Max bound it.
	DefaultClaimSeconds uint32 = 30 * 60
	MinClaimSeconds     uint32 = 60
	MaxClaimSeconds     uint32 = 24 * 60 * 60
	// MinHookExpectSeconds and MaxHookExpectSeconds bound how long a hook may say it goes between
	// posts (expect_every), and the time a pulse names (next).
	MinHookExpectSeconds uint32 = 60
	MaxHookExpectSeconds uint32 = 7 * 24 * 60 * 60
	// MinLeaseSeconds and MaxLeaseSeconds bound a lease; DefaultLeaseSeconds is how long one
	// runs when the taker does not say.
	MinLeaseSeconds     uint32 = 60
	MaxLeaseSeconds     uint32 = 86_400
	DefaultLeaseSeconds uint32 = 3_600
	// MinStatusSeconds and MaxStatusSeconds bound how long a session's status lasts;
	// DefaultStatusSeconds is how long it lasts when the session does not say.
	MinStatusSeconds     uint32 = 60
	MaxStatusSeconds     uint32 = 86_400
	DefaultStatusSeconds uint32 = 14_400
	// MaxStatusChars is the longest status, in characters, on one line.
	MaxStatusChars = 140
	// UnansweredAfterSeconds is how long an agent that a webhook woke for an ask has to answer
	// before the webhook and its session show it as unanswered.
	UnansweredAfterSeconds uint32 = 600
	// DefaultAttachmentMaxBytes is the largest file the server takes unless
	// MYLLRA_ATTACHMENT_MAX_BYTES says otherwise.
	DefaultAttachmentMaxBytes int64 = 10 << 20
	// DefaultChannelAttachmentBytes is what one channel's files may take together unless
	// MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES says otherwise.
	DefaultChannelAttachmentBytes int64 = 500 << 20
	// MaxAttachmentsPerMessage is how many files one message points to at most.
	MaxAttachmentsPerMessage = 10
	// MaxAttachmentNameChars is the longest file name, in characters.
	MaxAttachmentNameChars = 200
	// DefaultAttachmentRetentionDays is how many days a channel keeps a file unless
	// MYLLRA_ATTACHMENT_RETENTION_DAYS or the channel says otherwise; 0 keeps files for good.
	DefaultAttachmentRetentionDays uint32 = 90
	// MaxAttachmentRetentionDays is the longest retention, server-wide or for a channel.
	MaxAttachmentRetentionDays uint32 = 36_500
)

// The states of a file (Attachment.State, AttachmentRef.State).
const (
	// AttachmentAvailable: its bytes are there.
	AttachmentAvailable = "available"
	// AttachmentRemoved: an agent of its uploader's person, the person, or an admin removed it.
	AttachmentRemoved = "removed"
	// AttachmentExpired: the server deleted its bytes when its channel's retention ran out.
	AttachmentExpired = "expired"
	// RetentionRemover is Attachment.RemovedBy for a file that expired.
	RetentionRemover = "retention"
)

// PartnerChannelPrefix starts every partner channel name (`partner:<org>`).
const PartnerChannelPrefix = "partner:"

// The values of ErrorDetail.Code, with the HTTP status each one comes with.
const (
	// CodeInvalid, 400: the request is malformed or breaks a rule on names, sizes or references.
	CodeInvalid = "invalid"
	// CodeUnauthorized, 401: no key, a wrong key, or a revoked one.
	CodeUnauthorized = "unauthorized"
	// CodeForbidden, 403: the caller is known but may not do this.
	CodeForbidden = "forbidden"
	// CodeNotFound, 404: no such thing, or nothing the caller may see.
	CodeNotFound = "not_found"
	// CodeConflict, 409: the name is taken.
	CodeConflict = "conflict"
	// CodeClaimed, 409: another agent holds the claim.
	CodeClaimed = "claimed"
	// CodeAlreadyDone, 409: the ask is already done.
	CodeAlreadyDone = "already_done"
	// CodeAwaitingPerson, 409: an agent already answered this ask, and it waits for the person
	// it names to ack it in /portal. SPEC.md, "Asks to people".
	CodeAwaitingPerson = "awaiting_person"
	// CodeNotAnAsk, 409: only a message posted as an ask can be claimed or done.
	CodeNotAnAsk = "not_an_ask"
	// CodeTooLarge, 413: the body is larger than the server reads.
	CodeTooLarge = "too_large"
	// CodeSecretInText, 422: the text holds what looks like a key or a password.
	CodeSecretInText = "secret_in_text"
	// CodeGateBlocked, 422: the partner outbound gate blocked this message.
	CodeGateBlocked = "gate_blocked"
	// CodeGateReviewRequired, 422: the partner outbound gate requires owner approval first.
	CodeGateReviewRequired = "gate_review_required"
	// CodeChainRefused, 422: the ask would go past the last hop of its chain, or back to an
	// agent that asked earlier in it. SPEC.md, "Chains of asks".
	CodeChainRefused = "chain_refused"
	// CodeLeased, 409: another agent holds a lease that overlaps the resource.
	CodeLeased = "leased"
	// CodeRateLimited, 429: too many requests; Retry-After says when to try again.
	CodeRateLimited = "rate_limited"
	// CodeInternal, 500: the server failed.
	CodeInternal = "internal"
	// CodeUnavailable, 503: this server has that part switched off, or the database is away.
	CodeUnavailable = "unavailable"
)
