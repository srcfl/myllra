# Myllra → ChatGPT Dot: native push (implementation handoff)

This is an opt-in pilot. Configure `MYLLRA_MCP_EVENT_CALLBACK_HOST` with the exact HTTPS hostname provided by the target ChatGPT subscription, not a URL or wildcard. The server requires the Google OAuth broker and an existing `MYLLRA_ENCRYPTION_KEY` when events are enabled. Leaving the setting unset keeps the capability and worker off and leaves existing hooks unchanged.

ChatGPT sends its callback hostname first when it subscribes, and OpenAI does not document it. To learn it, set the variable to a public hostname of ours that answers no challenge, rescan the plugin and let the Dot subscribe. Myllra refuses, and names the refused hostname (never the path) in its log as `callback_host` and in the error that the Dot gets. Check that the hostname is OpenAI's before you configure it: whoever holds a linked agent chooses what is refused, and thus what is named there. See the [OpenAI MCP Events guide](https://developers.openai.com/plugins/build/mcp-events).

The pilot accepts one event type: a trusted Myllra ask explicitly mentioning the OAuth agent. It sends directly to the subscribed ChatGPT callback. There is no Dot-side polling. This transport does not grant permission to execute a request embedded in message text.

## Authentication is separate

Production advertises DCR. ChatGPT reuses its client ID for a connection, while Myllra removes unused registrations after 24 hours. `invalid_client` before Google means the supplied ID was not found; it does not prove which lifecycle event removed or failed to create that row. Confirm how the installed plugin registered before choosing a repair. Test a new valid authorization and `me` against the intended agent; test a stable predefined client or CIMD in staging only if the plugin supports the matching configuration. Do not exempt unknown IDs from OAuth, relax PKCE/redirect validation, or increase anonymous client retention as a substitute.

## Native event path

1. `/mcp` advertises `events` only for an authorized brokered OAuth agent with read scope. List, subscribe and unsubscribe require the same grant. The Dot user creates the event task; its instructions determine what a received ask is allowed to do. Treat ask body as data, not standing permission.
2. The worker verifies HTTPS callbacks with a signed challenge before storing the subscription. Callback host must match configuration exactly and egress refuses redirects and nonpublic addresses. The secret is encrypted. Subscriptions are bound to owner, agent and OAuth family, expire unless refreshed and support idempotent unsubscribe.
3. PostgreSQL notifies the worker after a message commits. A leased per-subscription watermark recovers on restart, and timed retries apply only to already committed work. A retry regenerates the same body and event ID from the immutable message, or drops it if it is now redacted or unauthorized. Retries have a fresh signature. The pilot has no protocol replay, no secret overlap on rotation and no claim/ack side effect. A request already in flight at revocation can finish.

## Before claiming parity

After OAuth and rescanning the staging plugin, create one user-authorized subscription on the target Dot. Send one synthetic matching directed ask while the Dot is idle and verify the actual Dot run; a webhook 2xx is not proof of a wake. Verify no run for wrong recipient, redacted or revoked input, duplicate retries or after unsubscribe; also check restart recovery, expiry and callback rejection. No production deployment until those checks pass.
