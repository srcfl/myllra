# Myllra in Go: architecture

This document governs the Go build of Myllra: one Go module, `github.com/srcfl/myllra`, that
builds the single binary, `myllra`. It replaced the Rust crate on the branch `go-port`. The Rust
build, its integration tests and the oracle that ran them against the Go binary are gone from the
tree; the tag `go-port-rust-oracle` is the last commit that has them, where all 415 of those tests
passed against the Go binary. The Rust paths named below (`src/…`, `tests/<file>.rs`) are there.

**The binary must be a drop-in replacement.** Everything in "Frozen contract" below must stay as
it is, byte for byte. Inside that boundary, the port also fixes the structure where the Rust
build had grown awkward. The refactors are listed under "Refactorings". Each one changes how
the code is laid out. None of them changes what goes over the wire.

## Rules for every unit

- Work goes on a branch named `goport/<unit-id>`, cut from `go-port`. Work locally only: no push,
  no deploy, no release, and never touch the branches `main` or `launch`.
- Never run anything against a production Myllra or the launcher. Tests use only
  `TEST_DATABASE_URL=postgres://myllra:myllra@127.0.0.1:55500/myllra_test`.
- The build runs with `CGO_ENABLED=0` and Go 1.26. Before each commit, all of these must pass:
  `gofmt -l .` (empty output), `go build ./...`, `go vet ./...`, `go test ./...`.
- Each commit is one change. Its message says what the change does and why, and ends with the
  `Co-Authored-By` line.
- Never print, log or commit a key (`myllra_sk_…`), a hook address (`myllra_in_…`), the admin
  token, a deployment token or the text of a message.

## Package map

```
cmd/myllra                 main: cli.Main(os.Args[1:]) and os.Exit; catches no signal itself
migrations                 the SQL files, embedded (migrations.FS); unchanged from Rust

── base: no Myllra logic, imported by everything ─────────────────────────────────────────
internal/version           Version, embedded from internal/version/VERSION, the one place the
                           version is written
internal/jsonx             serde-compatible JSON writer/reader, Value (serde_json::Value), and
                           form_urlencoded both ways (ParseForm, EncodeForm) for forms and queries
internal/api               src/api.rs: every wire type, header, prefix, code, limit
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
internal/rules             names, sizes, sessions, limits (rules.rs)
internal/mentions          @name parsing (mentions.rs)
internal/secrets           secret shapes, masking (secrets.rs)
internal/tokens            key/token minting and hashes (tokens.rs)
internal/crypto            enc:v1: AES-256-GCM secrets, the server's TLS files (src/crypto.rs)
internal/limits            rate limiters, throttles, samplers, stream tracker, metrics (limits.rs)
internal/incoming          a hook body into text + dedup key (incoming.rs)
internal/gate              partner gate Layer 1, PII masking, classifier seam (gate.rs)
internal/egress            outbound URL checks, the SSRF-safe HTTP client (outgoing.rs, half)
internal/jose              JWT/JWKS: verify, the one JWKS cache (oauth.rs, google_oauth.rs)

── server core ─────────────────────────────────────────────────────────────────────────
internal/core              every operation as a method on *core.Service (ops/*.rs, actor.rs,
                           diagnostics.rs, the SQL half of auth.rs); Caller, Admin, Actor

── server edges: transports, never SQL of their own ─────────────────────────────────────
internal/httpx             read bodies/queries/paths, write JSON and errors (http/extract.rs)
internal/web               landing page, assets, shared page shell (landing.rs, assets/)
internal/auth              who is calling: key, broker token, external OAuth, admin token
internal/extoauth          external OAuth 2.1 validation (oauth.rs)
internal/oauthbroker       built-in Google OAuth broker (google_oauth.rs, broker half)
internal/portal            /portal (google_oauth.rs, portal half)
internal/mcp               POST /mcp (mcp/*.rs)
internal/outbound          the webhook delivery worker (outgoing.rs, task half)
internal/httpapi           router, middleware, route table, REST handlers (http/mod.rs, handlers.rs)
internal/server            composition root: Config, Start, Running, Serve, Migrate
internal/testkit           the Go test harness (tests/common, tests/cli_support): test databases,
                           the server under test and its client, the myllra binary and its runs
internal/testkit/fake      the fake server the command line's tests run against (tests/cli_support)
internal/testkit/golden    the leaves' golden cases: testdata/rust_golden.jsonl, the Rust build's
                           answers, read and compared in one place

── command line ────────────────────────────────────────────────────────────────────────
internal/cli/cmdenv        Global flags, Env, Run (stdio), Outcome, Fail, Emit/EmitJSON/Note
internal/cli/argv          a generic clap-compatible parser; the tree is data
internal/render            answers as text (cli/render.rs)
internal/envfile           KEY=value files for workers (cli/env_file.rs)
internal/client            REST client, config file, OAuth login/refresh, SSE Follow
internal/svcunit           launchd / systemd user services (cli/service.rs)
internal/bridge            myllra bridge (cli/bridge/*)
internal/keeper            myllra keeper (cli/keeper/*)
internal/cli               the command tree, Main, every command
internal/archtest          a test that enforces the import rules below

── the acceptance suite: test files only ────────────────────────────────────────────────
tests/<file>               the Go port of tests/<file>.rs, on testkit, one package per file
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
testkit/golden                               ← apierr only, for the leaves' tests

cli/cmdenv, cli/argv, render, envfile        ← base only
  ↑
client → svcunit → bridge → keeper → cli → (server, for serve/migrate) ; cmd/myllra → cli
```

Two rules matter most:

- The command line never imports the server's internals. It reaches only `api`, and `server` for
  `myllra serve` and `myllra migrate`.
- Transports never run SQL. Every query lives in `core`, or in `db` for the platform itself.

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
| Rewording any message, or "fixing" SPEC.md drift in the code | The wire contract is frozen. Where SPEC.md and the code disagree, the code wins and SPEC.md gets fixed. Example: the wait recheck interval is 30 s in the code and 5 s in SPEC.md, so the delivery unit corrects SPEC.md. |
| One package per ops domain | Import cycles (see refactor 2). |
| `sqlc`, an ORM or a query builder | SQL stays text, the same as the Rust build. That makes it easy to compare by eye, and the schema is frozen. |
| Catching SIGINT in `main` | It would change the exit status of an interrupted `wait`. Only `server.Serve` handles signals. |

## Conventions

**Errors.** Failures the caller sees are `*apierr.Error`, built with the constructors in
`apierr`, which hold the Rust texts. Every other error is wrapped with `fmt.Errorf("…: %w", err)`
and returned. Only transports call `apierr.Classify`, and it does the logging. Do not log and
also return the same error. For `db.IsUniqueViolation` (23505), map the error to the Rust
`conflict` text at the call site. In the command line, a failure is `*cmdenv.Fail`, or a
`*client.Error` whose `Error()` gives the Rust one-line text.

**Context.** `ctx` is the first parameter of anything that does I/O. The 35-second request limit
is a context deadline set by middleware. Streams (`/api/v1/stream`, MCP GET) are exempt. Reading
a request body does not watch the context, so the middleware also makes the deadline the
connection's read deadline while a body is still coming (`httpapi/body.go`); never set
`http.Server.ReadTimeout`, which would cut the streams off. Held waits watch the Hub, `ctx`, and
`Hub.Stopping()`.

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
- Port the Rust `#[cfg(test)]` tests of each file into `_test.go` next to the code, keeping the
  Rust test names as Go names (`legacy_tests::old_prefixes_still_match` →
  `TestOldPrefixesStillMatch`) or in a comment.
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
- The Go ports in `tests/` are the acceptance suite. To run the Rust integration tests
  (`tests/*.rs`) against a Go binary again, check out the tag `go-port-rust-oracle` and use its
  `tools/oracle` (`build.sh`, then `MYLLRA_TEST_BIN=<binary> run.sh`); all 415 passed there.
- A Rust integration test file `tests/<file>.rs` is ported into a test-only package of its own,
  `tests/<file>/<file>_test.go` (its package name without the underscores), as cargo built each
  file as a crate of its own: its helpers and its `TestMain` stay its own, and `go test` runs the
  files in parallel. One Go test per Rust test, named after it. What several files need goes in
  `testkit`, such as `API.CallTool` for an MCP tool call and `API.Begin`, `AtOnce` and `API.Try`
  for requests under way at once. With no non-test file, such a package is outside the archtest.
- `MYLLRA_TEST_BIN=<a myllra binary>` turns the tables: the Go tests that use `testkit` then run
  that binary as `myllra serve` (a child process set up through the environment) and as the
  command line. With a Rust build of the tag `go-port-rust-oracle`, a ported test is checked
  against the Rust build it was ported from; `go test ./tests/...` passed that way too.
- Golden files from the Rust build (`testdata/rust_*`, `serde_golden.json`, `clap.golden`, the
  route list) stay as they are: they are the contract as the Rust build answered it. The
  generators that wrote them needed the Rust source and are at the tag. A golden file changes only
  with a deliberate change of the contract, and the commit says so.

**Style.** Use `gofmt`, keep doc comments on everything exported, and write comments in the plain
style of the Rust source. Dependencies: the standard library, `github.com/jackc/pgx/v5`, and
`github.com/BurntSushi/toml` (for the config files of client, bridge and keeper). Anything else
needs a line in this document first.

## How the port was done

The two sections below are the history of the port, kept for whoever reads its commits.

### Stub convention

The skeleton compiles because every function or type that one unit provides and another unit
calls already exists. Each one sits in the package it will finally live in, in a file named
`zz_stub_<unit-id>.go`.

- Functions and methods have the final signature and the body `panic("not ported: <unit-id>")`.
- Types are complete: every field the callers need, with the final names and tags. A unit may add
  unexported fields to its own types.
- Constants and variables hold their real values where the skeleton knew them. Where it did not,
  they hold the zero value (for example `web.BaseCSS`, `mcp.Instructions`, `core.MessageSelect`),
  and the owning unit fills them in.
- **A unit owns its stub files.** It ports the code into properly named files and deletes its
  `zz_stub_<unit-id>.go` files in the same branch. It must keep every exported signature that the
  stub declared. If a signature has to change, change every caller in the same commit and say so
  in the commit message.
- `grep -rn 'not ported:' internal/` lists the work that is left. When the port is done it lists
  nothing.

The port is done: no stub file is left, and the tests' ways of skipping while a unit was a stub
(helpers that turned a `not ported` panic into a skip, and probes that called another unit
first) went with them. A test that reaches a missing piece now fails.

### Units

| id | Rust files | Go files written (stub files removed) |
|----|-----------|--------------------------------------|
| wire | src/api.rs (ported in the skeleton), src/server/http/extract.rs | jsonx/decode.go, httpx/read.go (jsonx/zz_stub_wire.go, httpx/zz_stub_wire.go) |
| leaves | rules.rs, mentions.rs, secrets.rs, tokens.rs, incoming.rs, src/crypto.rs, limits.rs | one file per package (each zz_stub_leaves.go) |
| platform | server/mod.rs, state.rs, notify.rs, error.rs, ops/mod.rs, src/lib.rs, src/main.rs | server/server.go, server/env.go, db/open.go, db/migrate.go, db/listen.go, testkit/testkit.go |
| http | http/mod.rs, http/handlers.rs, landing.rs | httpapi/router.go, middleware.go, routes.go, handlers.go; web/landing.go |
| auth | auth.rs, actor.rs, diagnostics.rs | auth/auth.go; core/actor.go, core/diagnostics.go, core/callers.go |
| extoauth | oauth.rs | extoauth/extoauth.go, jose/jose.go |
| messages | ops/access, render, write, chain, reach, messages, channels, skills | core/*.go of the same names, core/publish.go, core/sql.go |
| delivery | ops/delivery, ops/webhooks, outgoing.rs | core/delivery.go, core/webhooks.go, outbound/outbound.go, egress/egress.go |
| claims | ops/claims, person_asks, hooks, leases | core/claims.go, person_asks.go, hooks.go, leases.go |
| people-routing | ops/people, ops/routing | core/people.go, core/routing.go |
| agents-admin | ops/agents, ops/admin | core/directory.go, agents.go, admin.go, auditchain.go, metrics.go |
| partners | ops/partners, gate.rs | core/partners.go, gate/gate.go |
| google | google_oauth.rs | oauthbroker/*.go, portal/*.go (+ portal/templates) |
| mcp | mcp/http, jsonrpc, methods, mod, resources, results, version | mcp/*.go |
| mcp-tools | mcp/tools.rs | mcp/tools.go |
| argv | cli/mod.rs | cli/argv/argv.go, cli/main.go, cli/tree.go |
| client | cli/client.rs, cli/config.rs, cli/oauth.rs | client/*.go (also ports wait.rs's parse_sse_message as Follow) |
| commands | cli/commands.rs, cli/render.rs, cli/admin.rs, cli/agents.rs | cli/commands.go, admin.go, agents.go; render/render.go |
| services | cli/service.rs, cli/wait.rs, cli/claude_channel.rs | svcunit/svcunit.go, cli/wait.go, cli/claude_channel.go |
| bridge-worker | cli/bridge/adapters.rs, cli/bridge/config.rs, cli/env_file.rs | bridge/config.go, bridge/adapters.go, envfile/envfile.go |
| bridge | cli/bridge/mod.rs, runner.rs, state.rs, service.rs | bridge/bridge.go, runner.go, state.go, service.go |
| keeper | cli/keeper/mod, config, state, brief, gh, work, service | keeper/*.go except run.go |
| keeper-watches | cli/keeper/run.rs | keeper/run.go |

The paths above are short forms. The exact Rust paths, the related Rust integration tests and
the notes for each unit are in the unit list the workflow hands out. A unit that depends on
another works against that unit's stubs and does not wait for it.

## Frozen contract checklist

Each change checks the items that apply to it. The contract is what the Rust build did; a change
to it is a change of SPEC.md first.

- [ ] **HTTP bytes.** Status codes, header names and values, JSON bodies byte for byte (field
      order, `[]` for empty lists, `null` for missing values, serde escaping, ryu floats, AutoSi
      times), error codes and texts, `Retry-After`, `WWW-Authenticate`.
- [ ] **Router behaviour.**
  - No path cleaning or redirects.
  - 404 text: "No route has this path; check the address against SPEC.md."
  - 405 with code `invalid`: "This route does not take this method; check the method."
  - HEAD answers wherever GET does.
  - Body limit 64 KiB, answered 413 `too_large`.
  - 35-second limit, answered 503 "The request took longer than 35 seconds; try again."
- [ ] **Headers on every response.**
  - `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`.
  - `Myllra-Version` and `Myller-Version`.
  - `Cache-Control: no-store` everywhere except `/healthz`.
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
  - Wait holds at most 25 s and rechecks every 30 s (the code; SPEC.md gets fixed).
  - Claims last 60 s to 24 h. Leases last 60 s to 86 400 s.
  - Webhook back-off goes from 5 s up to 15 min.
  - Shutdown drains for 8 s, then closes the pool within 1 s.
- [ ] **Environment.** Every variable the server and CLI read keeps its name, its default and its
      error text.
