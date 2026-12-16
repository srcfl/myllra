package core_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// BenchmarkMessages measures service calls against a migrated Postgres database.
// As in the core tests, the service has no rate limiter.
func BenchmarkMessages(b *testing.B) {
	d := testkit.NewDB(b)
	ctx := b.Context()
	tr := testkit.SeedTraffic(b, d, 12, 10000, 30, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	s := core.New(core.Deps{DB: d, Hub: db.NewHub()})
	c := &core.Caller{OwnerID: tr.Persons[0], Handle: "p1-claude", Session: "bench", Scopes: []string{"read", "write"}}
	if err := d.Pool.QueryRow(ctx, "select id from agents where handle = $1", c.Handle).Scan(&c.AgentID); err != nil {
		b.Fatal(err)
	}
	b.Run("Read50", func(b *testing.B) {
		for b.Loop() {
			if got, err := s.Read(ctx, c, "team-1", api.ReadQuery{}); err != nil || len(got.Messages) != 50 {
				b.Fatalf("read returned %d messages: %v", len(got.Messages), err)
			}
		}
	})
	b.Run("IdleWait", func(b *testing.B) {
		q := api.WaitQuery{Timeout: new(uint64)}
		for b.Loop() {
			if got, err := s.Wait(ctx, c, q); err != nil || len(got.Messages) != 0 {
				b.Fatalf("idle wait returned %d messages: %v", len(got.Messages), err)
			}
		}
	})
	for _, span := range []int{100, tr.Messages} {
		b.Run(fmt.Sprintf("LookAbove/%d", span), func(b *testing.B) {
			reader := core.ReaderOf(c)
			for b.Loop() {
				if _, err := core.LookAbove(ctx, d.Pool, reader, int64(tr.Messages-span), 20); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	// The look of a wake-up, over the newest message alone.
	for _, look := range []struct{ name, sql string }{{"Scan", core.ScanSQL}, {"One", core.OneSQL}} {
		b.Run("WakeUp/"+look.name, func(b *testing.B) {
			r := core.ReaderOf(c)
			top := int64(tr.Messages)
			for b.Loop() {
				if _, err := d.Pool.Exec(ctx, look.sql, top-1, r.AgentID, r.OwnerID, r.Session, top, int64(21), true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	for _, tc := range []struct{ name, text string }{
		{"Plain", "ready"},
		{"Mention", "@p2-claude ready"},
		{"Long", strings.Repeat("data", 4096)},
	} {
		b.Run("Post/"+tc.name, func(b *testing.B) {
			req := api.PostRequest{Text: tc.text}
			for b.Loop() {
				if _, err := s.Post(ctx, c, "team-1", req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkFeedFanout includes the post, LISTEN wakeup, HTTP streams and test
// readers. Wait for every reader before posting again so no backlog builds up.
func BenchmarkFeedFanout(b *testing.B) {
	for _, n := range []int{1, 8} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			srv := testkit.Start(b)
			key := srv.SeedAgent(b, "alice", "alice-a")
			s := core.New(core.Deps{DB: srv.DB})
			c, err := s.CallerForKey(b.Context(), &key, "bench")
			if err != nil {
				b.Fatal(err)
			}
			readers := make([]*testkit.Events, n)
			for i := range readers {
				res := srv.Agent(key).Open(b, "feed", nil)
				if res.StatusCode != http.StatusOK {
					b.Fatal(res.StatusCode)
				}
				readers[i] = testkit.ReadEvents(b, res)
			}
			for b.Loop() {
				post, err := s.Post(b.Context(), c, "own", api.PostRequest{Text: "hello"})
				if err != nil {
					b.Fatal(err)
				}
				want := strconv.FormatInt(post.Message.ID, 10)
				for _, r := range readers {
					if e, ok := r.Next(5 * time.Second); !ok || e.ID != want {
						b.Fatalf("got event %q, want %s", e.ID, want)
					}
				}
			}
		})
	}
}
