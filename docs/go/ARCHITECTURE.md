# Myllra in Go: architecture

This document describes the Go code of Myllra: one Go module, `github.com/srcfl/myllra`, that
builds the single binary, `myllra`. A second module in `tui/` builds `myllra-tui`, a chat client
that the first knows nothing of ("The terminal client" below), and a third in `pwa/` the web app's
gateway, `myllra-web` ("The web app" below). Myllra was written in Rust up to 0.11.1; 0.12.0 is this Go
build, a drop-in replacement for it. The tag `go-port-rust-oracle` is the last commit with the Rust
code, its integration tests and the oracle that ran them against the Go binary, where all 415
passed.

**The binary stays a drop-in replacement.** Agents still run older command lines against the
server, and the server's database must keep working under 0.11.1 too, so everything in "Contract
checklist" below stays as it is, byte for byte, unless SPEC.md changes first. Inside that
boundary the port also fixed the structure where the Rust build had grown awkward; "Refactorings"
lists what changed and why. None of it changes what goes over the wire.

CLAUDE.md says how to check, push, deploy and release a change.

## Package map

```
cmd/myllra                 main: cli.Main(os.Args[1:]) and os.Exit; catches no signal itself
migrations                 the SQL files, embedded (migrations.FS)

── base: no Myllra logic, imported by everything ─────────────────────────────────────────
internal/version           Version, embedded from internal/version/VERSION, the one place the
                           version is written
internal/jsonx             serde-compatible JSON writer/reader, Value (serde_json::Value), and
                           form_urlencoded both ways (ParseForm, EncodeForm) for forms and queries
internal/api               every wire type, header, prefix, code, limit
internal/htmlx             the one HTML escaper (& < > " ')
internal/rustcompat        Rust's text forms that reach users: {:?} of a string (Rust 1.95's
                           Unicode tables), from_utf8_lossy, io::Error (musl's texts),
                           create_dir_all, PathBuf joins, url::Url::parse
internal/tomlx             config files read by serde's rules on BurntSushi's parser: required and
                           default fields, enums, deny_unknown_fields, toml 0.8's error texts
internal/tlsx              rustls as the Rust build had it: key exchanges and suites (Config), and
                           for every outgoing client Mozilla's roots alone (roots.pem, written from
                           webpki-roots by tlsx/genroots), ClientConfig and reqwest's Transport

── server platform ──────────────────────────────────────────────────────────────────────
internal/db                pool, Querier, InTx, advisory-lock registry, sqlx-compatible
                           migrator, LISTEN task and the wake Hub
internal/apierr            the error type (status, code, text, claim, Retry-After) + Classify

── server leaves: plain logic, no SQL, no HTTP ──────────────────────────────────────────
internal/rules             names, sizes, sessions, limits
internal/mentions          @name parsing
internal/secrets           secret shapes, masking
internal/tokens            key/token minting and hashes
internal/crypto            enc:v1: AES-256-GCM secrets, the server's TLS files
internal/limits            rate limiters, throttles, samplers, stream tracker, metrics
internal/incoming          a hook body into text + dedup key
internal/gate              partner gate Layer 1, PII masking, classifier seam
internal/egress            outbound URL checks, the SSRF-safe HTTP client
internal/jose              JWT/JWKS: verify, the one JWKS cache
internal/mcpevents         the MCP Events wire format: event encoding and signed callback
                           headers, the standard library alone; only mcp imports it

── server core ─────────────────────────────────────────────────────────────────────────
internal/core              every operation as a method on *core.Service; Caller, Admin, Actor

── server edges: transports, never SQL of their own ─────────────────────────────────────
internal/httpx             read bodies/queries/paths, write JSON, errors and server-sent events
internal/web               landing page, assets, shared page shell
internal/auth              who is calling: key, broker token, external OAuth, admin token
internal/extoauth          external OAuth 2.1 validation
internal/oauthbroker       built-in Google OAuth broker
internal/portal            /portal, the person's own pages
internal/mcp               /mcp
internal/outbound          the webhook delivery worker
internal/httpapi           router, middleware, route table, REST handlers
internal/server            composition root: Config, Start, Running, Serve, Migrate
internal/testkit           the test harness: test databases,
                           the server under test and its client, the myllra binary and its runs
internal/testkit/fake      the fake server the command line's tests run against
internal/testkit/golden    the recorded answers of the Rust build, read and compared in one place,
                           and AtVersion, which reads their version as this build's

── command line ────────────────────────────────────────────────────────────────────────
internal/cli/cmdenv        Global flags, Env, Run (stdio), Outcome, Fail, Emit/EmitJSON/Note
internal/cli/argv          a generic clap-compatible parser; the tree is data
internal/render            answers as text
internal/envfile           KEY=value files for workers
internal/client            REST client, config file, OAuth login/refresh, SSE Follow
internal/svcunit           launchd / systemd user services
internal/bridge            myllra bridge
internal/keeper            myllra keeper
internal/cli               the command tree, Main, every command
internal/archtest          a test that enforces the import rules below

── the acceptance suite: test files only ────────────────────────────────────────────────
tests/<area>               the acceptance suite, on testkit, one test-only package per area

── the terminal client: a module of its own, github.com/srcfl/myllra/tui ────────────────
tui/chat                   the client without a screen: what the agent may read, kept up to date,
                           what the person writes, and the messages kept on disk
tui/ui                     draws tui/chat in a terminal, with Bubble Tea
tui/cmd/myllra-tui         main: flags, sign-in as the command line does it, start and end
tui/chattest               a fake server with channels and messages, for the tests of chat and ui
tui/acceptance             the whole program against a real server; test files only

── the web app: a module of its own, github.com/srcfl/myllra/pwa ────────────────────────
pwa/push                   Web Push: sealed subscriptions, VAPID, encryption, the notes' words, and the
                           webhook receiver that sends them
pwa/gateway                the server beside the app: its files, the sign-in cookie, the few API
                           requests it passes on, and a device's webhook
pwa/web                    the app itself, in TypeScript; embed.go puts the built files in the binary
pwa/cmd/myllra-web         main: settings, start and stop
pwa/acceptance             the gateway against a real server; test files only
```

### Import direction

Imports only point down this list. `internal/archtest/imports_test.go` holds the exact list of
what each package may import, and `go test` fails on any import outside it. If you add a package
or an import edge, add it in that test and explain it here.

```
base (version, jsonx, api, htmlx, rustcompat, tomlx, tlsx)  ← api imports jsonx; jsonx and
  ↑                                                 tomlx import rustcompat; rustcompat and tlsx
                                                    import nothing
db, apierr                                   ← platform
  ↑
leaves (rules … jose)                        ← may import base, apierr, each other
  ↑
core                                         ← base + leaves + platform
  ↑
httpx, web → auth, extoauth, oauthbroker, portal, mcp, outbound → httpapi → server → testkit

testkit/fake                                 ← base only, so the tests of any package may use it;
                                               testkit imports it to point the binary at a fake
testkit/golden                               ← apierr and version only, for the tests that
                                               compare with recorded answers

cli/cmdenv, cli/argv, render, envfile        ← base only
  ↑
client → svcunit → bridge → keeper → cli → (server, for serve/migrate) ; cmd/myllra → cli

tui/chat → tui/ui → tui/cmd/myllra-tui       ← api, render, client and cmdenv; nothing imports them

pwa/push → pwa/gateway → pwa/cmd/myllra-web  ← api, jsonx, tlsx and version; nothing imports them
```

`mcp` is the one edge that imports a leaf of its own, `mcpevents`, for the wire format of the
MCP Events callbacks it delivers.

Two rules matter most:

- The command line never imports the server's internals. It reaches only `api`, and `server` for
  `myllra serve` and `myllra migrate`.
- Transports never run SQL. Every query lives in `core`, or in `db` for the platform itself.

### The terminal client

`myllra-tui` is a chat window for the person behind the agents. It lives in `tui/`, with a `go.mod`
of its own that points at this module (`replace github.com/srcfl/myllra => ../`), for two reasons:

- **Myllra stays small.** A modern terminal interface needs a library, and that library brings
  some fifteen modules. They are in `tui/go.mod` alone: the root `go.mod`, the binary `myllra` and
  the image hold none of them. All the server has for it is `GET /api/v1/feed` (SPEC.md, "Watching
  without a cursor"), which any program that shows messages can use.
- **It can be replaced.** `tui/chat` holds everything a chat client needs and draws nothing; a test
  keeps it free of every module but ours. `tui/ui` is one way to draw it. Another frontend, or a
  move of `tui/` to a repository of its own, leaves the rest as it is. Such a move would also have to
  do something about `internal/`, which only a module under this path may import.

Its path lies under this module's, which is why Go lets it use `internal/client`: the same config
file, keys, token refresh and TLS as the command line. The import rules above hold for it too.

Modules it may use: `charm.land/bubbletea/v2` (the loop, the keyboard and a renderer that writes only
what changed), `charm.land/bubbles/v2` (the text boxes), `charm.land/lipgloss/v2` (styles and the
boxes on top), `github.com/charmbracelet/x/ansi` (the width of text) and
`github.com/charmbracelet/x/term` (whether there is a terminal), with what those need. modules.txt
lists them all. A change to the root `go.mod` can change `tui/go.mod` as well: run `go mod tidy` in
`tui/` after it.

### The web app

`pwa/` is a chat client in the browser, which a phone or a desktop can install. It has a `go.mod` of
its own for the reason `tui/` has, and one more: it runs as a process of its own, `myllra-web`, at an
address beside the server it talks to. The server holds nothing of it and has no setting for it.

- **The gateway** is Go's standard library and this module's `internal/api`, `internal/jsonx`,
  `internal/tlsx` and `internal/version`, so it adds no module to `modules.txt`. It stores nothing. A
  sign-in lives in a sealed cookie, so no script in the browser ever holds a token.
- **Notifications** use the webhooks every agent has (SPEC.md, "Webhooks"): a device's push
  subscription is sealed into the webhook's own `authorization`, and Myllra sends it back with each
  post. Myllra decides who gets a message and when to try again, as it does for any webhook.
- **The app** is TypeScript with Preact, built by npm. `pwa/web/package.json` names its three runtime
  packages, and `pwa/README.md` the size it may have. None of it is in the Go module graph.

## Refactorings

### Adopted

| # | Refactor | Why |
|---|----------|-----|
| 1 | **No god object.** `core.Service` gets explicit `core.Deps` (DB, Hub, logger, public URL, cipher, classifier, limits, metrics, egress client, clock). Settings that only a transport needs (admin token, trust_proxy, allowed origins, OAuth config, the auth-failure limiter) live in that transport. | Rust's `AppState` handed every handler every setting. In Go the dependencies can be seen and tests can build a Service with only what they need. |
| 2 | **One core package, one file per domain.** All of `ops/*.rs` become methods on `*core.Service`. Signature: `(ctx, c *Caller \| a Admin, typed args) (api.X, error)`. | The ops call each other in a ring: messages↔partners, claims↔partners, people↔claims↔webhooks. In Go that ring would be an import cycle if split into packages. With one package and one file per Rust module, review stays local. |
| 3 | **The caller is passed as an argument, never stored in `context`.** Only `auth.NewAdmin` can make an `Admin` value. | Who is acting is a typed argument the compiler checks, not a hidden context value. |
| 4 | **Authenticate once.** One `auth.Authenticator` serves REST, MCP and the portal. The failure limiter and the order of checks are shared. | The Rust build did this in three places, with small differences in how failures were counted. The observable behaviour of each path stays as it is. |
| 5 | **Errors are classified once, at the edge.** Ops return `*apierr.Error` for failures the caller should see, and a wrapped error for everything else. `apierr.Classify` turns a deadline into 503 "took longer than 35 seconds", an unreachable database into 503, and anything else into a logged 500. | Rust logged inside `From<sqlx::Error>` at every `?`. Doing it in one place logs each failure exactly once and still gives the same answer. |
| 6 | **One lock registry.** All advisory-lock keys (7586001…7586005) and both lock forms live in `db/locks.go`, as `XactLock` (bigint) and `XactLock2` (two int4, with `agent_id & 0x7fffffff`). | They were constants spread across five ops files. The values and forms do not change. |
| 7 | **One publish pipeline.** `Service.Publish` plus `AfterPublish` do insert, mentions, relayed copies and notify-after-commit for posts, hook posts, `done` outcomes and gate releases. | Rust repeated `resolve_mentions` → `insert` → `notify_new` at seven call sites. The SQL text and the order of effects stay as they are. |
| 8 | **One agent directory.** `core.CreatePerson`, `CreateAgent`, `MintKey` and `RemoveAgent` (in `directory.go`). Each entry point (admin API, owner API, portal, Google sign-in, external OAuth) keeps its own checks, texts and audit records. | Rust had five copies of that SQL with drifting invariants (handle uniqueness under `HandlesLock`, own channel, default agent). `Removal.RevokeOAuthTokens` keeps today's difference: the portal revokes the agent's OAuth tokens, the admin API does not. |
| 9 | **google_oauth.rs (3,700 lines) is split** into `oauthbroker` (the OAuth server and provisioning) and `portal` (the person's pages). The shared page shell is in `web`, the escaper in `htmlx`, and JWT checks in `jose`. | It is one unit of work, but no longer one file. |
| 10 | **One JWKS cache and verifier** (`jose`), used by both external OAuth and the Google broker. **One HTML escaper** (`htmlx`). | There were two JWKS caches and three identical escapers. `html.EscapeString` cannot replace the escaper: it writes `&#34;` where the pages have `&quot;`. |
| 11 | **Each MCP tool is one value**: name, title, description, schema, annotations and parser together (`mcp.Tool`), and each parsed call runs itself (`mcp.Call`). | Rust had a table, a `Call` enum, a parser `match` and a run `match`, which had to be kept in step by hand. |
| 12 | **A declarative REST route table** with generic adapters: JSON in, core method, status out. The router is our own: no path cleaning, raw segments, HEAD for GET, and JSON 404/405 answers. | Handlers were 900 lines of the same five lines each. `net/http`'s ServeMux cleans paths and redirects, so its 404/405 behaviour would break the contract. |
| 13 | **CLI seams.** Commands run on a `*cmdenv.Run` (stdio and env passed in), so they can be tested without starting a process. `client.TokenSource` replaces the client's own config-file writes. One `client.Follow` reads the SSE stream for `listen`, `claude-channel` and the bridge. `render` is its own package, so the keeper and bridge can use it. | The Rust CLI could only be tested by running the binary, and three loops parsed SSE separately. |
| 14 | **An archtest on imports** (see above). | It keeps refactors 1–13 from coming undone. |
| 15 | **Rust's text forms and serde's config rules live once.** `rustcompat` holds how the Rust build printed a `{:?}` string, mended bad UTF-8, worded an I/O error and joined a path, and what `url::Url::parse` accepted. `tomlx` reads TOML configs with serde's required/default/enum rules and error texts, as `jsonx` does for JSON. | Each unit that printed one of these texts was writing its own copy (the client, the bridge, the keeper, core), and the copies drift. A config typo now reads `unknown variant \`foo\`, expected one of …` in Go as it did in Rust. |
| 16 | **One outgoing TLS and transport.** `tlsx` carries Mozilla's roots in the binary (`roots.pem`, written by `tlsx/genroots` from the webpki-roots crate the Rust build locked, with Mozilla's name constraints applied as webpki did) and trusts no others. Every outgoing client (CLI, bridge, keeper, `update --check`, webhooks, Google sign-in, external OAuth) gets its TLS from `tlsx.ClientConfig` and, except the webhook client with its own dialer, its transport from `tlsx.Transport(connect)`: HTTP/1.1, no compression, the proxy from the environment. The server's TLS (`crypto.ServerTLSConfig`) shares `tlsx.Config`. | reqwest with `rustls-tls-webpki-roots` never read the system store, and Go's default does. Left as it was, the static binary failed every HTTPS call on a host without a CA bundle (FROM scratch, Alpine without ca-certificates, some CI sandboxes), and trusted roots from the system store and `SSL_CERT_FILE` that the Rust build refused. Five clients also cloned `http.DefaultTransport` and each set HTTP/1.1, compression and the connect timeout by hand, two of them not at all. |
| 17 | **Tests that cost the database time once.** Test databases are copies of one migrated template per set of migrations; database tests run in parallel within testkit's slots; the leaves read their golden cases through `testkit/golden`; the route table is checked against a recorded copy of the Rust router (`httpapi/testdata/rust_routes.txt`). | Each test ran all migrations on its own database, one after the other: `go test ./...` spent most of its time there, and after a change to core it took a minute. Six packages held the same golden reader word for word. Checks that parsed the Rust source would have stopped checking anything once it is gone. |

### Rejected

| Proposal | Why not |
|----------|---------|
| `encoding/json/v2` | It needs `GOEXPERIMENT=jsonv2`, and its defaults still differ from serde (HTML escaping, nil slices, time format). `jsonx` is small and is tested against serde's output. |
| chi, cobra, a JWT library, a Prometheus client | Each would change the bytes on the wire: path cleaning and 404/405, clap's help and errors, JWKS caching, the metrics text. The standard library plus our own small code keeps every byte under our control. |
| Merging the two duration parsers (`parse_ttl` / `parse_expiry` / `parse_duration` in the CLI vs `bridge::parse_duration_secs`) | Their error texts differ, and the texts are part of the contract. Both stay. |
| Changing whether admin agent removal revokes OAuth tokens | It is a behaviour change with no test. It is recorded as `core.Removal` so that someone can decide it later. |
| Rewording any message during the port, or "fixing" SPEC.md drift in the code | The port changed no bytes on the wire. Where SPEC.md and the code disagreed, the code won and SPEC.md was fixed. Example: the wait recheck interval was 30 s in the code and 5 s in SPEC.md, so SPEC.md was corrected. A message changes now as any contract change does: SPEC.md and the golden files with it. |
| One package per ops domain | Import cycles (see refactor 2). |
| `sqlc`, an ORM or a query builder | SQL stays text, the same as the Rust build. That makes it easy to compare by eye, and the schema changes only by new migrations. |
| Catching SIGINT in `main` | It would change the exit status of an interrupted `wait`. Only `server.Serve` handles signals. |

## Conventions

**Errors.** Failures the caller sees are `*apierr.Error`, built with the constructors in
`apierr`, which hold the Rust texts. Every other error is wrapped with `fmt.Errorf("…: %w", err)`
and returned. Only transports call `apierr.Classify`, and it does the logging. Do not log and
also return the same error. For `db.IsUniqueViolation` (23505), map the error to the Rust
`conflict` text at the call site. In the command line, a failure is `*cmdenv.Fail`, or a
`*client.Error` whose `Error()` gives the Rust one-line text.

**Context.** `ctx` is the first parameter of anything that does I/O. Middleware gives the
handler 35 seconds to prepare an ordinary response. Setup for `/api/v1/stream`, `/api/v1/feed`
and MCP GET has the same limit. Each SSE write has up to 35 seconds to flush, and a feed ends
after 15 minutes. A stream with `ack=true` acks only flushed messages, once per batch or on
exit. A final cursor write may outlive a disconnect by up to 10 seconds.

Reading a request body does not watch the context, so middleware also sets the connection's
read deadline while a body is still coming (`httpapi/body.go`). Setting `http.Server.ReadTimeout`
would cut the streams off. Held waits watch the Hub, `ctx`, and `Hub.Stopping()`.

**Logging.** Use `log/slog`, with JSON to stderr, and `LOG_LEVEL` sets the level. Log fields are
`error`, `route`, `status`, `ms`, `agent` (handle) and `session`. Never log a query string, a
header, a body, message text, a key, a token, a hook address or a webhook secret. Types that hold
one of these must implement `String`/`LogValue` to hide it.

**JSON.**
- Write: everything that goes on the wire, into a file the program writes, or into a log value
  goes through `jsonx`. Use `jsonx.Marshal` for derive-ordered structs. Use
  `jsonx.MarshalSorted` (or `jsonx.Value`) for anything Rust built through `json!` or
  `serde_json::to_value`: MCP envelopes and results, schemas, audit `detail`. Use
  `jsonx.MarshalPretty` for `to_string_pretty`.
- Read: `jsonx.DecodeStrict` for request bodies (serde's rules and its error texts in 400s),
  `jsonx.DecodeQuery` for query strings, and plain `encoding/json` only where leniency is
  harmless (the client reading answers, `api` round-trip tests).
- Mapping:
  - `Option<T>` → `*T`.
  - `skip_serializing_if` → `omitempty`.
  - `#[serde(default)]` on a non-pointer field → `serde:"default"`.
  - A default that is not the zero value → `jsonx.Defaulter`.
  - `#[serde(other)]` enum → a string type whose `UnmarshalText` maps unknown words to
    `"unknown"`.
  - Internally tagged enum → custom `MarshalJSON`/`UnmarshalJSON` (see `api.Author`).
  - `DateTime<Utc>` → `time.Time`, written in AutoSi format.

**SQL.**
- SQL is text, byte-identical to the Rust queries where it can be (same column order, same
  casts), and lives next to the operation that runs it.
- Fragments shared across domains (`MessageSelect`, `NamesAPersonSQL`, `ClosedSQL`,
  `UnansweredSQL`) are exported constants in `core`.
- Use `db.Querier`, so a function works on both the pool and a transaction, and use `db.InTx` for
  transactions.
- Lock keys come only from `db/locks.go`.
- No migration that has run ever changes. A new migration is a new file, and the migrator
  checksums it with SHA-384 the way sqlx does.

**Tests.**
- Unit tests go in `_test.go` next to the code. Many keep, in a comment, the name of the Rust
  test they were ported from.
- Golden bytes beat structural comparisons for anything on the wire.
- Tests that need Postgres use `testkit.NewDB`/`testkit.Start`, which fail (not skip) when
  `TEST_DATABASE_URL` is unset, as the Rust harness did. They refuse a database whose name does
  not end in `_test`. A top-level test and its subtests hold one slot while they have databases
  open: at most `testkit.PerProcess` per test binary, and across all of `go test ./...` no more
  than Postgres's `max_connections` has room for (session advisory locks in the base database).
- A migrated test database is a copy of the template `myllra_tmpl_<digest>_test`, which the first
  process to need it migrates under an advisory lock (`testkit/template.go`). The servers under
  test therefore start on a migrated database; the migrator's own tests start from
  `testkit.EmptyDB`.
- Tests that take a database call `t.Parallel()` (core's world constructors do it for theirs), so
  the slots, not the order of the file, decide how many run at once. A test that needs the process
  to itself (`t.Setenv`, `os.Chdir`) cannot be parallel; say why next to it.
- A check of something that happens after an answer (a cursor the stream moves after it sends, a
  lease the webhook worker lets go after it moves the cursor) waits for it with a deadline rather
  than reading it once.
- `tests/` is the acceptance suite. To run the Rust build's integration tests against a binary
  again, check out the tag `go-port-rust-oracle` and use its `tools/oracle` (`build.sh`, then
  `MYLLRA_TEST_BIN=<binary> run.sh`).
- Each area of the acceptance suite is a test-only package of its own, `tests/<area>/`: its
  helpers and its `TestMain` stay its own, and `go test` runs the packages in parallel. What
  several need goes in `testkit`, such as `API.CallTool` for an MCP tool call and `API.Begin`, `AtOnce` and `API.Try`
  for requests under way at once. With no non-test file, such a package is outside the archtest.
- `MYLLRA_TEST_BIN=<a myllra binary>` turns the tables: the Go tests that use `testkit` then run
  that binary as `myllra serve` (a child process set up through the environment) and as the
  command line. With a build of the tag `go-port-rust-oracle`, the tests run against the Rust
  build; `go test ./tests/...` passed that way too.
- The golden files (`testdata/rust_*`, `serde_golden.json`, `clap.golden`, the route list) are
  the contract as the Rust build answered it, recorded by generators that are at the tag. The
  recorded version 0.11.1 is read as this build's (`golden.AtVersion`). Any other change to a
  golden file is a deliberate change of the contract, and the commit says so.

**Style.** Use `gofmt`, keep doc comments on everything exported, and write comments in the plain
style of the code around them. Dependencies: the standard library, `github.com/jackc/pgx/v5`, and
`github.com/BurntSushi/toml` (for the config files of client, bridge and keeper). Anything else
needs a line in this document first. `tui/` has a list of its own ("The terminal client").

## The port

The port was done in units on the branch `go-port`, each against stubs of the others, and merged
into `main` as 0.12.0 (commit 1d421fe). Its commits, and the tag `go-port-rust-oracle`, hold the
unit list and the Rust files each unit replaced.

## Contract checklist

Each change checks the items that apply to it. The contract is what the server and command line
answered at 0.11.1, the last Rust release, and what clients in the field still expect; a change to
it is a change of SPEC.md first.

- [ ] **HTTP bytes.** Status codes, header names and values, JSON bodies byte for byte (field
      order, `[]` for empty lists, `null` for missing values, serde escaping, ryu floats, AutoSi
      times), error codes and texts, `Retry-After`, `WWW-Authenticate`.
- [ ] **Router behaviour.**
  - No path cleaning or redirects.
  - 404 text: "No route has this path; check the address against SPEC.md."
  - 405 with code `invalid`: "This route does not take this method; check the method."
  - HEAD answers wherever GET does.
  - Body limit 64 KiB, answered 413 `too_large`.
  - If the handler takes longer than 35 seconds to prepare a response, return 503.
    Once ready, a download may take longer, as long as each 32 KiB leaves within 35 seconds.
- [ ] **Headers on every response.**
  - `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`.
  - `Myllra-Version` and `Myller-Version`.
  - `Cache-Control: no-store` everywhere except `/healthz`, the fonts and the icons.
  - The pages keep their CSP, including the script hash of `/oauth/cli-callback`.
- [ ] **Extract texts.** The body, path, query and unreadable-body texts of `extract.rs`. An
      all-whitespace body counts as `{}` where the route takes an optional body.
- [ ] **Legacy names.** Old `myller_` prefixes, `Myller-*` headers and `MYLLER_*` env vars are
      still accepted. Webhook posts carry both header sets plus `X-Hub-Signature-256`.
- [ ] **MCP.**
  - Protocol versions, `initialize` text, tool names, descriptions and schemas (sorted keys).
  - `structuredContent` with sorted keys, `content[0].text` in struct order.
  - JSON-RPC codes, status codes (200/202/400/401/405/406), Origin checks, SSE.
- [ ] **CLI.**
  - Every command, flag, alias, help text and `--version` output.
  - Usage errors as one line, `myllra: <first line>; see myllra --help`, exit 1.
  - Exit code 2 for a `wait` that timed out.
  - Output text from `render`, and `--json` printing the server's body as it came.
- [ ] **Files.** The client config TOML, the bridge and keeper TOML and state JSON, service units
      and plists: same paths and same format, including file modes 0600/0700.
- [ ] **Database schema.** Migrations unchanged, embedded. The `_sqlx_migrations` table is written
      exactly as sqlx writes it: version, description (file name with `_` → space), installed_on,
      success, checksum = SHA-384 of the file bytes, execution_time in ns. The migrator takes
      advisory lock `0x3d32ad9e * crc32(current_database())`. A database migrated by Rust must
      start under Go with no migration running again, and the reverse must also hold.
- [ ] **Advisory locks.** 7586001 messages (bigint), 7586002 handles (bigint), 7586003 skills
      (int4, int4 with `agent_id & 0x7fffffff`), 7586004 webhooks (int4, int4), 7586005 leases
      (bigint).
- [ ] **Secrets at rest.** SHA-256 token hashes (and SHA-512 where Rust used it), the `enc:v1:`
      AES-256-GCM format and key derivation, and webhook HMAC signatures (golden vectors in
      `api_test.go`), all byte-identical.
- [ ] **Outgoing TLS.** Every HTTPS client trusts Mozilla's roots alone, from `tlsx` (webpki-roots
      1.0.12 in the Rust build), never the system store, `SSL_CERT_FILE` or `SSL_CERT_DIR`; it
      offers ALPN `http/1.1` and rustls' key exchanges. A new client starts from `tlsx.Transport`
      or `tlsx.ClientConfig`, never from `http.DefaultTransport` or `http.DefaultClient`.
- [ ] **Audit chain.** Entries are written so that the database trigger computes the same hash.
      `detail` JSON has sorted keys exactly as serde_json wrote it, and `verify` recomputes the
      chain the same way.
- [ ] **Timing.**
  - Wait holds at most 25 s. Streams recheck every 30 s even if a notification is lost.
  - Claims last 60 s to 24 h. Leases last 60 s to 86 400 s.
  - Webhook back-off goes from 5 s up to 15 min.
  - Shutdown drains for 8 s; then the workers finish and the pool closes, within 1 s together.
- [ ] **Environment.** Every variable the server and CLI read keeps its name, its default and its
      error text.
