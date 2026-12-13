package testkit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

// The harness's own guard: it must never let a test reach a database whose name does not end
// in _test (tests/harness.rs). No database needed.

// harness.rs a_test_database_url_passes
func TestATestDatabaseURLPasses(t *testing.T) {
	for _, url := range []string{
		"postgres://myllra:myllra@127.0.0.1:5432/myllra_test",
		"postgres://h:h@db/myllra_ci_test?sslmode=disable",
	} {
		if _, err := testkit.CheckTestURL(url); err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
}

// harness.rs a_name_without_the_test_suffix_is_refused
func TestANameWithoutTheTestSuffixIsRefused(t *testing.T) {
	for _, url := range []string{
		"postgres://myllra:myllra@127.0.0.1:5432/myllra",
		"postgres://myllra:myllra@127.0.0.1:5432/myllra_testing",
		"postgres://myllra:myllra@127.0.0.1:5432/",
		"postgres://myllra:myllra@127.0.0.1:5432",
		"postgres://myllra:myllra@127.0.0.1:5432/_test",
		"postgres://myllra:myllra@127.0.0.1:5432/myllra/x_test",
	} {
		if _, err := testkit.CheckTestURL(url); err == nil {
			t.Errorf("%s passed", url)
		}
	}
}

// harness.rs a_dbname_in_the_query_is_refused, and the other keys pgx takes a database from.
func TestADbnameInTheQueryIsRefused(t *testing.T) {
	for _, url := range []string{
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?dbname=myllra",
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?sslmode=disable&dbname=myllra",
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?DBNAME=myllra",
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?dbname=y_test",
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?db%6Eame=myllra",
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?database=myllra",
		"postgres://myllra:myllra@127.0.0.1:5432/x_test?service=prod",
	} {
		if _, err := testkit.CheckTestURL(url); err == nil {
			t.Errorf("%s passed", url)
		}
	}
}

// harness.rs not_a_url_is_refused
func TestNotAURLIsRefused(t *testing.T) {
	if _, err := testkit.CheckTestURL("myllra_test"); err == nil {
		t.Fatal("a bare name passed")
	}
}

func TestNewDBIsAFreshMigratedDatabaseOfItsOwn(t *testing.T) {
	var names [2]string
	for i := range names {
		d := testkit.NewDB(t)
		if err := d.Pool.QueryRow(context.Background(), "select current_database()").Scan(&names[i]); err != nil {
			t.Fatal(err)
		}
		var migrations int
		if err := d.Pool.QueryRow(context.Background(), "select count(*) from _sqlx_migrations").Scan(&migrations); err != nil || migrations != 29 {
			t.Fatalf("%d migrations: %v", migrations, err)
		}
		if !strings.HasPrefix(names[i], "myllra_") || !strings.HasSuffix(names[i], "_test") || len(names[i]) != len("myllra_0123456789abcdef_test") {
			t.Fatalf("the database is named %s", names[i])
		}
	}
	if names[0] == names[1] {
		t.Fatal("two tests share a database")
	}
}

func TestTheDatabasesAreDroppedWhenTheTestEnds(t *testing.T) {
	var name string
	t.Run("makes one", func(t *testing.T) {
		d := testkit.NewDB(t)
		if err := d.Pool.QueryRow(context.Background(), "select current_database()").Scan(&name); err != nil {
			t.Fatal(err)
		}
	})
	if name == "" {
		t.Skip("no database was made")
	}
	d := testkit.NewDB(t)
	var left bool
	if err := d.Pool.QueryRow(context.Background(), "select exists (select 1 from pg_database where datname = $1)", name).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left {
		t.Fatalf("%s is still there", name)
	}
}

func TestATestAndItsSubtestsShareOneSlot(t *testing.T) {
	t.Run("two databases and a subtest", func(t *testing.T) {
		testkit.NewDB(t)
		testkit.NewDB(t)
		t.Run("one more", func(t *testing.T) {
			testkit.NewDB(t)
			if n := testkit.HeldSlots(t); n != 1 {
				t.Fatalf("%d slots held", n)
			}
			// Another process, here another session, cannot take it.
			other, err := pgx.Connect(context.Background(), os.Getenv("TEST_DATABASE_URL"))
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close(context.Background())
			for _, n := range testkit.MySlots() {
				var got bool
				if err := other.QueryRow(context.Background(), "select pg_try_advisory_lock($1, $2)", testkit.SlotClass, n).Scan(&got); err != nil || got {
					t.Fatalf("another session took slot %d (%v)", n, err)
				}
			}
		})
		if n := testkit.HeldSlots(t); n != 1 {
			t.Fatalf("%d slots held", n)
		}
	})
	if n := testkit.HeldSlots(t); n != 0 {
		t.Fatalf("%d slots held after the databases were dropped", n)
	}
}

func TestTheSlotsFitWhatPostgresHasRoomFor(t *testing.T) {
	// 100 connections less 3 for superusers, as compose.yaml and CI run Postgres.
	for room, want := range map[int]int{97: 7, 597: 57, 30: 1, 0: 1} {
		if got := testkit.SlotsFor(room); got != want {
			t.Errorf("room for %d connections: %d slots, not %d", room, got, want)
		}
	}
}

// A server on its own database, with clients bound to a key and a session, that comes back on
// the same address after a restart.
func TestAServerAnswersItsClients(t *testing.T) {
	srv := testkit.Start(t)
	if srv.AdminToken == nil || !strings.HasPrefix(srv.URL, "http://127.0.0.1:") || !strings.HasSuffix(srv.DBName, "_test") {
		t.Fatalf("%+v", srv)
	}
	srv.Anon().Get(t, "/healthz").Expect(t, http.StatusOK)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a").Session("laptop/web")
	var me api.Me
	fredrik.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Agent.Handle != "fredrik-a" || me.Session != "laptop/web" {
		t.Fatalf("%+v", me)
	}
	srv.Anon().Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	srv.Restart(t)
	fredrik.Get(t, "me").Expect(t, http.StatusOK)
}

// The helpers for posts, waits, channels and claims that tests/common had.
func TestTheHelpersPostWaitFollowAndExpire(t *testing.T) {
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a").Session("macbook/infra")
	tobias.CreateChannel(t, "alarms")
	fredrik.Follow(t, "alarms")
	if srv.HasCursor(t, "fredrik-a", "default") {
		t.Fatal("a cursor before the first wait")
	}
	if cursor := fredrik.StartCursor(t); cursor != srv.NewestID(t) {
		t.Fatalf("the cursor starts at %d, not the newest message", cursor)
	}
	if !srv.HasCursor(t, "fredrik-a", "default") || srv.HasCursor(t, "tobias-a", "macbook/infra") {
		t.Fatal("the first wait makes the cursor of its own session only")
	}

	said := tobias.Say(t, "alarms", "Disk on db-1 is 91 % full.")
	ask := tobias.Ask(t, "alarms", "Who takes it?")
	if said.Ask || !ask.Ask || ask.Channel != "alarms" || srv.NewestID(t) != ask.ID {
		t.Fatalf("%+v %+v", said, ask)
	}
	heard := fredrik.Wait(t, "timeout=0")
	if len(heard.Messages) != 2 || heard.Messages[0].ID != said.ID || heard.Messages[1].ID != ask.ID {
		t.Fatalf("%+v", heard)
	}

	claim := "messages/" + strconv.FormatInt(ask.ID, 10) + "/claim"
	fredrik.Post(t, claim, map[string]any{}).Expect(t, http.StatusOK)
	tobias.Post(t, claim, map[string]any{}).ExpectError(t, http.StatusConflict, "claimed")
	srv.ExpireClaim(t, ask.ID)
	got := tobias.Get(t, "messages/"+strconv.FormatInt(ask.ID, 10)).Expect(t, http.StatusOK).Value(t)
	if state, _ := got.Get("message").Get("claim").Get("state").AsString(); state != "expired" {
		t.Fatalf("the claim is %q after it ran out: %s", state, got)
	}
	tobias.Post(t, claim, map[string]any{}).Expect(t, http.StatusOK)
}

// tests/common's start_without_admin and seed_agent.
func TestAServerWithoutAdminTakesSeededAgents(t *testing.T) {
	srv := testkit.Start(t, testkit.WithoutAdmin)
	if srv.AdminToken != nil {
		t.Fatal("an admin token without the admin API")
	}
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	if !strings.HasPrefix(key, "myllra_sk_") || len(key) != len("myllra_sk_")+43 {
		t.Fatalf("a seeded key of %d characters", len(key))
	}
	var me api.Me
	srv.Agent(key).Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Agent.Handle != "fredrik-a" || me.Owner.Handle != "fredrik" || me.OwnChannel != "own-fredrik" {
		t.Fatalf("%+v", me)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Admin did not panic without an admin token")
		}
	}()
	srv.Admin()
}

// A test's customizations reach the server's configuration, after the harness's own.
func TestStartTakesTheTestsChanges(t *testing.T) {
	var seen server.Config
	srv := testkit.Start(t, func(c *server.Config) { c.AllowedOrigins = []string{"https://claude.ai"} },
		func(c *server.Config) { seen = *c })
	if seen.PublicURL != testkit.PublicURL || !seen.WebhooksLocal || len(seen.AllowedOrigins) != 1 || seen.AdminToken == nil {
		t.Fatalf("%v", seen)
	}
	srv.Anon().Get(t, "/healthz").Expect(t, http.StatusOK)
}

func TestARedirectComesBackAsItCameWhenAsked(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/from" {
			http.Redirect(w, r, "/to", http.StatusSeeOther)
			return
		}
		_, _ = w.Write([]byte(`{"here":true}`))
	}))
	defer target.Close()
	srv := &testkit.Server{URL: target.URL}
	srv.Anon().Get(t, "/from").Expect(t, http.StatusOK)
	got := srv.Anon().NoRedirects().Get(t, "/from").Expect(t, http.StatusSeeOther)
	if got.Header.Get("Location") != "/to" {
		t.Fatalf("%v", got.Header)
	}
}

// The client sends no User-Agent of its own, as reqwest did, and the test's own when it sets one.
func TestAClientSendsNoUserAgentUnlessTheTestDoes(t *testing.T) {
	seen := make(chan []string, 2)
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Values("User-Agent")
	}))
	defer target.Close()
	client := (&testkit.Server{URL: target.URL}).Agent("k")
	client.Get(t, "/plain").Expect(t, http.StatusOK)
	if got := <-seen; len(got) != 0 {
		t.Errorf("a plain request sent User-Agent %q", got)
	}
	req := client.Request(t, http.MethodGet, "/mine", nil)
	req.Header.Set("User-Agent", "myllra/0.4.0")
	client.Do(t, req).Expect(t, http.StatusOK)
	if got := <-seen; len(got) != 1 || got[0] != "myllra/0.4.0" {
		t.Errorf("the test's User-Agent arrived as %q", got)
	}
}

// Try sends from other goroutines and gives back what went wrong instead of failing the test.
func TestTrySendsFromAnyGoroutine(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	client := (&testkit.Server{URL: target.URL}).Anon()
	reqs := []*http.Request{client.Request(t, http.MethodGet, "/a", nil), client.Request(t, http.MethodGet, "/b", nil)}
	answers := make(chan int, len(reqs))
	for _, req := range reqs {
		go func() {
			resp, err := client.Try(req)
			if err != nil {
				t.Error(err)
			}
			answers <- resp.Status
		}()
	}
	for range reqs {
		if got := <-answers; got != http.StatusTeapot {
			t.Errorf("status %d", got)
		}
	}
	target.Close()
	if _, err := client.Try(client.Request(t, http.MethodGet, "/gone", nil)); err == nil {
		t.Error("Try to a closed server gave no error")
	}
}
