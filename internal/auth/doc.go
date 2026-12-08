// Package auth tells who is calling (src/server/auth.rs, the HTTP half): an agent with a key, a
// brokered OAuth access token or an external OAuth 2.1 token, or the operator with the admin
// token. One Authenticator serves REST, MCP and the portal, so the failure limit and the order of
// checks are the same everywhere. The SQL that finds a caller lives in core.
package auth
