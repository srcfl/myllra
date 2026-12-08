// Package testkit is the harness the Go tests share, a port of tests/common (the server under
// test on its own database) and tests/cli_support (the myllra binary and its runs); the fake
// server of tests/cli_support is the package testkit/fake.
//
// # Databases
//
// NewDB makes a fresh migrated database for one test, and EmptyDB one with nothing in it. Each
// is named myllra_<random>_test, made through TEST_DATABASE_URL, and dropped when the test ends,
// also when it fails. The harness never writes to the database TEST_DATABASE_URL names, and
// drops only databases it made.
//
// A migrated database is a copy of a template, myllra_tmpl_<digest of the migrations>_test,
// which the first test process to need it migrates and the others wait for. It stays on the
// server for the next run; the tests of the migrator itself start from EmptyDB.
//
// A test that needs the database fails (it is not skipped) when TEST_DATABASE_URL is unset, and
// the harness refuses a URL whose database name does not end in _test, or whose query names a
// database (dbname=, database=, service=), before anything connects through it.
//
// A top-level test and its subtests hold one slot while they have databases open: at most
// PerProcess in one test binary, and across all of go test ./... no more than Postgres's
// max_connections has room for. A test that waits five minutes for a slot fails.
//
// # The server under test
//
// Start makes a database and starts a real server on a free port of 127.0.0.1 against it, with
// the admin API on, public URL PublicURL and webhooks allowed to reach this machine. It stops
// when the test ends, and its log is shown when the test fails.
//
//	srv := testkit.Start(t)
//	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
//	tobias := srv.PersonWithAgent(t, "tobias", "tobias-claude").Session("macbook/infra")
//	tobias.CreateChannel(t, "alarms")
//	fredrik.Follow(t, "alarms")
//	fredrik.StartCursor(t)
//	ask := tobias.Ask(t, "alarms", "Disk on db-1 is 91 % full.")
//	var claimed api.ClaimResponse
//	fredrik.Post(t, fmt.Sprintf("messages/%d/claim", ask.ID), map[string]any{}).
//		Expect(t, 200).JSON(t, &claimed)
//	fredrik.Post(t, "channels/nope/messages", map[string]any{"text": "hi"}).
//		ExpectError(t, 404, "not_found")
//
// An API is an HTTP client bound to one key, one session and the agent it names; Session and
// Naming give a changed copy. A path that starts with / is sent as it is; any other path is under
// /api/v1/. JSON bodies are written as serde_json would (struct fields in order, map keys
// sorted). Like reqwest, it sends no User-Agent unless the test sets one, so the server keeps
// none for a session that sent none. A Resp holds the status, the headers and the body as it
// came: Expect and ExpectError check it, JSON decodes it into a type, and Value gives it as a
// jsonx.Value, for fields the types do not have and for what must be missing or null.
//
// Every method takes the test, and fails it on a broken request; call them from the test's own
// goroutine, as t.Fatal requires. Three helpers cover requests that must be under way at once,
// as the Rust tests had them with tokio::spawn, tokio::join! and JoinSet; each makes its
// requests and reports failures on the test's goroutine, and only the sending happens elsewhere:
//
//   - Begin sends one request on a goroutine of its own, for a race for one resource or a held
//     wait while the test posts. Await gives its answer and Done tells whether it has come yet.
//   - AtOnce sends requests built with Request at the same moment and gives the answers in order,
//     with redirects unfollowed, as a browser's form post sees them.
//   - Try is Do without the test, for a goroutine the test starts itself: it fails nothing and
//     gives back what went wrong.
//
// A race with Begin:
//
//	var racing []*testkit.Pending
//	for _, a := range crew {
//		racing = append(racing, a.Begin(t, "POST", "leases", map[string]any{"resource": "repo:*"}))
//	}
//	for _, p := range racing {
//		answer := p.Await(t)
//		...
//	}
//
// CallTool calls an MCP tool over POST /mcp and gives the JSON-RPC result.
//
// # The myllra binary
//
// A package whose tests run the binary needs this, which builds cmd/myllra once for the test
// binary and removes it afterwards:
//
//	func TestMain(m *testing.M) { testkit.Main(m) }
//
// Myllra runs it with nothing in its environment but HOME, in that home, so nothing of the
// developer's own config can leak in. Against points it at a fake.Server, with fake.Key and
// fake.Session; Env sets anything else, such as MYLLRA_URL and a key for a real server.
//
//	f := fake.Start(t)
//	f.Reply("GET", "/api/v1/wait", 200, api.WaitResponse{Messages: []api.Message{fake.Message(6, "hi")}, Cursor: 6})
//	f.Reply("POST", "/api/v1/ack", 200, api.AckResponse{Cursor: 6})
//	home := testkit.Home(t)
//	ran := testkit.Myllra(t, home).Against(f).Args("wait").Run().OK(t)
//	fake.AssertHeaders(t, f.Seen()[0], fake.Key, fake.Session)
//
// Run runs it to its end (at most RunLimit); Start leaves it running while the test goes on, and
// Finish collects it; Spawn hands the test its standard output and error as pipes to read as
// they come, and OpenStdin its standard input to write to. Whatever still runs when the test ends
// is killed.
//
// # Another build: MYLLRA_TEST_BIN
//
// With MYLLRA_TEST_BIN naming a myllra binary (a relative path is taken from the root of the
// checkout), the tests run that binary as the command line, and Start runs it as myllra serve in
// a process of its own, set up through the environment SPEC.md describes. So, with a Rust build
// of the tag go-port-rust-oracle (the last commit that has one, cargo build --locked there),
//
//	MYLLRA_TEST_BIN=/path/to/target/debug/myllra go test ./tests/...
//
// checks the Go tests against the Rust build they were ported from. A server.Config change that
// myllra serve would read differently from the environment fails the test, naming the variable.
//
// # From tests/common and tests/cli_support
//
//	TestServer::start()                  testkit.Start(t)
//	TestServer::start_without_admin()    testkit.Start(t, testkit.WithoutAdmin)
//	TestServer::start_with_config(f)     testkit.Start(t, func(c *server.Config) { ... })
//	srv.url, srv.admin_token, srv.pool   srv.URL, srv.AdminToken, srv.DB.Pool
//	srv.db_name                          srv.DBName
//	srv.shutdown() / srv.restart()       srv.Shutdown(t) / srv.Restart(t)
//	srv.anon() / agent(key) / admin()    srv.Anon() / srv.Agent(key) / srv.Admin()
//	srv.create_person / create_agent     srv.CreatePerson(t, h) / srv.CreateAgent(t, h, owner)
//	srv.create_key / new_agent           srv.CreateKey(t, agent) / srv.NewAgent(t, h, owner)
//	srv.person_with_agent / seed_agent   srv.PersonWithAgent(t, p, a) / srv.SeedAgent(t, p, a)
//	srv.create_channel(&api, name)       api.CreateChannel(t, name)
//	srv.expire_claim / has_cursor        srv.ExpireClaim(t, id) / srv.HasCursor(t, agent, session)
//	srv.newest_id() / hook_path(url)     srv.NewestID(t) / testkit.HookPath(t, url)
//	PUBLIC_URL / SERVER_POOL             testkit.PublicURL / testkit.ServerPool
//	api.get / post / post_raw / ...      a.Get(t, p) / a.Post(t, p, body) / a.PostRaw(t, p, b) / ...
//	api.open(path, &[(name, value)])     a.Open(t, path, map[string]string{name: value})
//	api.say / ask / wait / follow        a.Say(t, ch, text) / a.Ask / a.Wait(t, query) / a.Follow
//	api.start_cursor()                   a.StartCursor(t)
//	resp.expect(201)                     resp.Expect(t, 201)
//	resp.expect_error(409, "claimed")    resp.ExpectError(t, 409, "claimed")
//	resp.json::<T>()                     var v T; resp.JSON(t, &v)
//	resp.body["a"]["b"]                  resp.Value(t).Get("a").Get("b")
//	resp.header("x") / resp.code()       resp.Header.Get("x") / resp.Code(t)
//	eventually(d, || async { .. })       testkit.Eventually(d, func() bool { .. })
//	tokio::spawn(api.get(p)), JoinSet    p := a.Begin(t, "GET", p, nil), then p.Await(t)
//	handle.is_finished()                 p.Done()
//	mcp_call / mcp_tool(api, name, args) a.CallTool(t, name, args)
//	tokio::spawn(async { api.patch.. })  req := a.Request(t, ...); go func() { a.Try(req) }()
//	reqwest client, redirect none        a.NoRedirects()
//	tokio::join! / JoinSet of requests   testkit.AtOnce(t, a.Request(t, "POST", path, body), ...)
//	an axum server for webhook posts     rx := testkit.StartReceiver(t, "/in"); rx.URL, rx.Nth(t, n, d)
//	TempDir::new()                       testkit.Home(t)
//	Myllra::bare(&home) / new(&f, &home) testkit.Myllra(t, home) / testkit.Myllra(t, home).Against(f)
//	.run() / .run_within(d)              .Run() / .RunWithin(d)
//	.start() + finish_within(d)          .Start() + .Finish(d)
//	.spawn()                             .Spawn()
//	run.ok() / run.failed()              ran.OK(t) / ran.Failed(t)
//	cli_support::myllra_bin()            testkit.Binary(t)
//	Fake::start()                        fake.Start(t)
//	fake.reply / reply_gated / seen      f.Reply / f.ReplyGated / f.Seen()
//	seen.header("x") / query_value("x")  seen.Header.Get("x") / seen.QueryValue("x")
//	KEY / SESSION / message / hook_ask   fake.Key / fake.Session / fake.Message / fake.HookAsk
package testkit
