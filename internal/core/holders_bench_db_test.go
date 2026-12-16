package core_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// BenchmarkHeldStreams posts a message for one agent while n others hold streams that it is not
// for: every message wakes them all. An operation is the post, the LISTEN wake-up and the
// delivery; lookups/op is how many times the server took a database connection for it.
func BenchmarkHeldStreams(b *testing.B) {
	for _, n := range []int{10, 100, 300} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			srv := testkit.Start(b)
			ctx, cancel := context.WithCancel(b.Context())
			defer cancel()
			hub := db.NewHub()
			listener, err := db.Listen(ctx, srv.DB.Pool.Config().ConnString())
			if err != nil {
				b.Fatal(err)
			}
			go listener.Run(ctx, hub)
			s := core.New(core.Deps{DB: srv.DB, Hub: hub})
			caller := func(i int) *core.Caller {
				key := srv.SeedAgent(b, fmt.Sprintf("h%d", i), fmt.Sprintf("h%d-a", i))
				c, err := s.CallerForKey(ctx, &key, "bench")
				if err != nil {
					b.Fatal(err)
				}
				return c
			}
			from := caller(0)
			if _, err := srv.DB.Pool.Exec(ctx, "insert into channels (name, kind) values ('bench', 'team')"); err != nil {
				b.Fatal(err)
			}
			got := make(chan int64, 16)
			for i := 1; i <= n; i++ {
				c := caller(i)
				start, err := s.OpenStream(ctx, c, nil)
				if err != nil {
					b.Fatal(err)
				}
				first := i == 1
				go s.RunStream(ctx, c, start, true, func(m api.Message) bool {
					if first {
						got <- m.ID
					}
					return true
				})
			}
			time.Sleep(300 * time.Millisecond)
			before := srv.DB.Pool.Stat().AcquireCount()
			for b.Loop() {
				post, err := s.Post(ctx, from, "bench", api.PostRequest{Text: "@h1-a hello"})
				if err != nil {
					b.Fatal(err)
				}
				select {
				case id := <-got:
					if id != post.Message.ID {
						b.Fatalf("got %d, want %d", id, post.Message.ID)
					}
				case <-time.After(5 * time.Second):
					b.Fatal("no delivery")
				}
			}
			b.ReportMetric(float64(srv.DB.Pool.Stat().AcquireCount()-before)/float64(b.N), "lookups/op")
		})
	}
}
