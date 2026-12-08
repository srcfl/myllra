package testkit_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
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
		if err := d.Pool.QueryRow(context.Background(), "select count(*) from _sqlx_migrations").Scan(&migrations); err != nil || migrations != 18 {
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

// A server on its own database, with clients bound to a key and a session. It needs the whole
// server, so it waits for the units that port the transports.
func TestAServerAnswersItsClients(t *testing.T) {
	srv := testkit.Start(t, nil)
	if srv.AdminToken == nil || !strings.HasPrefix(srv.URL, "http://127.0.0.1:") {
		t.Fatalf("%+v", srv)
	}
	srv.Anon().Get(t, "/healthz").Expect(t, http.StatusOK, nil)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a").Session("laptop/web")
	var me api.Me
	fredrik.Get(t, "me").Expect(t, http.StatusOK, &me)
	srv.Anon().Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	srv.Restart(t)
	fredrik.Get(t, "me").Expect(t, http.StatusOK, nil)
}
