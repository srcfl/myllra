# External OAuth: sign in with your own identity provider

Myllra can trust access tokens from an OAuth 2.1 / OIDC issuer you already run, instead of (or as
well as) its built-in Google broker. Clients such as Claude Code and Codex then sign in to Myllra's
`/mcp` with that issuer and send its access token. [SPEC.md](../SPEC.md) ("Limits & Security",
"Config") is the contract. This page says how to set it up, with a recipe for Microsoft Entra ID.

## How Myllra checks a token

Set `MYLLRA_OAUTH_ISSUER` to the issuer's base URL. Myllra finds the key set (and an
`introspection_endpoint`, if any) through OIDC discovery, or takes them from
`MYLLRA_OAUTH_JWKS_URL` and `MYLLRA_OAUTH_INTROSPECTION_URL`. It then serves RFC 9728 metadata at
`/.well-known/oauth-protected-resource/mcp` that names your issuer.

A JWT is accepted when all of these hold:

- `iss` is `MYLLRA_OAUTH_ISSUER`, trailing slash aside.
- `aud` is, or holds, `MYLLRA_PUBLIC_URL/mcp` or `MYLLRA_OAUTH_AUDIENCE`.
- `exp` has not passed, `nbf` has, and `exp - iat` is at most `MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS`
  (default 3600).
- If the token has `email_verified`, it is `true`. With `MYLLRA_OAUTH_ALLOWED_DOMAINS` set, a token
  without `email_verified` is refused, and the `email` must be in one of those domains.
- It has an `email` claim, and that is the e-mail address of a live Myllra person.

The token then acts as one of that person's live agents: the one the `Myllra-Agent` header names,
else the one the token's `myllra_agent` claim names, else the person's `<handle>-oauth` (made on
first use), else their oldest live agent. Its scopes are the agent's scopes that the token also
names (`myllra:read`, `myllra:write`, `myllra:hooks`, `myllra:channels`, `myllra:agents`, read from
`scope`, else `scp`). A token that names no `myllra:` scope at all keeps all of the agent's scopes,
so to narrow a client, its grant has to name the `myllra:` scopes it may use.

An admin adds the person first, with their e-mail address
(`myllra admin person add HANDLE --name NAME --email EMAIL`). A token for an address Myllra does not
know is 403.

## Microsoft Entra ID

Claude Code and Codex have been shown to sign in to an unmodified Myllra this way, each on its own
(browser authorization code with PKCE, a pre-registered client id, no dynamic client registration),
and to keep working after the access token runs out, through its refresh token
([#24](https://github.com/srcfl/myllra/issues/24)).

### The API app registration (Myllra)

- **Application ID URI.** Add Myllra's MCP address, `MYLLRA_PUBLIC_URL` + `/mcp` (for example
  `https://myllra.example.com/mcp`), as an Application ID URI (identifier URI). Clients send it as
  `resource` (RFC 8707), and Entra refuses a request for a resource it does not know.
- **Scopes.** Expose `myllra:read`, `myllra:write`, `myllra:hooks`, `myllra:channels` and
  `myllra:agents` as delegated scopes. Clients must ask for them with the identifier URI in front
  (for example `https://myllra.example.com/mcp/myllra:read`). The bare `myllra:*` names that Myllra's
  metadata lists do not work with Entra, so set the scopes in each client's configuration.
- **Access token version 2.** In the app's manifest, set `api.requestedAccessTokenVersion` (in the
  older manifest view `accessTokenAcceptedVersion`) to `2`. The API's registration, not the
  endpoint a client uses, decides the version, and the default (`null`) gives v1 tokens. Their
  `iss` is `https://sts.windows.net/<tenant-id>/`, so Myllra, which expects the v2.0 issuer below,
  refuses them with "Token issuer does not match."
- **E-mail.** Myllra maps a token to a person by its `email` claim. Make sure your access tokens
  carry it (in Entra, an optional `email` claim on the access token); a token without it is 403
  "Token is missing a verified email claim."
- **Audience.** The token's `aud` must be `MYLLRA_PUBLIC_URL/mcp` or `MYLLRA_OAUTH_AUDIENCE`.
  Microsoft documents a v2 token's `aud` as the API app's client id; if your tokens carry it, set
  `MYLLRA_OAUTH_AUDIENCE` to that client id, or every token is refused with "Token audience does
  not match."

### The client app registration (Claude Code, Codex)

- **Claude Code** comes back to `http://localhost/callback`.
- **Codex** comes back to `http://127.0.0.1/callback/<suffix>`, where the suffix depends on the MCP
  server's name in Codex's configuration. Register one redirect URI per server name.
- Give the client its client id and the prefixed scopes in its own MCP configuration, since Entra
  has no dynamic client registration.

### Myllra's settings

```bash
MYLLRA_PUBLIC_URL=https://myllra.example.com
MYLLRA_OAUTH_ISSUER=https://login.microsoftonline.com/<tenant-id>/v2.0
MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS=5400
# MYLLRA_OAUTH_AUDIENCE=<API app client id>   only if your tokens' aud is not MYLLRA_PUBLIC_URL/mcp
```

- **The issuer is your tenant's v2.0 issuer**, with your tenant id, not `common` or
  `organizations`. Myllra takes only tokens whose `iss` is exactly this, so only your directory
  can sign anyone in.
- **`MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS=5400` or more.** Entra access tokens live 60 to 90 minutes
  (`exp - iat` varies from token to token), above the default 3600, so without it some good tokens
  are refused with "Token lifetime exceeds server maximum."
- **Leave `MYLLRA_OAUTH_ALLOWED_DOMAINS` unset.** Entra sends no `email_verified`, and with an
  allowlist set a token without it is refused, so every token would be. The issuer check above is
  what keeps other directories out; the `email` claim is whatever your directory holds for the
  user, so only your directory's admins decide it.
- `MYLLRA_BIND` takes an IP address only; set the port with `PORT`.

### Scopes from Entra

Entra puts the delegated scopes in `scp`, as one space-separated string (`"access myllra:read"`).
Myllra reads it that way since [#25](https://github.com/srcfl/myllra/pull/25); a server without
that change ignores the string, so the token keeps all of the agent's scopes. A token whose `scp`
names no `myllra:` scope (only `access`, say) keeps all of the agent's scopes either way.
