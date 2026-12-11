package core_test

import (
	"context"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/testkit"
)

// BenchmarkPersonOverview times the portal's overview and channel list over a busy month: by
// default 200,000 messages in 30 days (MYLLRA_BENCH_MESSAGES sets another number), seen by p1,
// who reads the team channels, #ops and their own. It logs each of the overview's queries on its
// own, the median of a few runs, so a slow one shows by name.
//
//	go test ./internal/core -run '^$' -bench PersonOverview -benchtime 20x
func BenchmarkPersonOverview(b *testing.B) {
	n := 200_000
	if v, err := strconv.Atoi(os.Getenv("MYLLRA_BENCH_MESSAGES")); err == nil && v > 0 {
		n = v
	}
	d := testkit.NewDB(b)
	ctx := context.Background()
	now := time.Now().UTC()
	seeded := time.Now()
	tr := testkit.SeedTraffic(b, d, 12, n, 30, now)
	b.Logf("seeded %s in %s", tr, time.Since(seeded).Round(time.Millisecond))
	s := core.New(core.Deps{DB: d, Now: func() time.Time { return now }})
	person := tr.Persons[0]

	channels, err := s.PersonChannels(ctx, person)
	if err != nil {
		b.Fatal(err)
	}
	var ids []int64
	for _, ch := range channels {
		ids = append(ids, ch.ID)
	}
	days := core.DayStarts(now, core.OverviewDays)
	times := append([]time.Time{now.Add(-24 * time.Hour), now.Add(-7 * 24 * time.Hour), now.Add(-30 * 24 * time.Hour)}, days...)
	median := func(run func() error) time.Duration {
		var took []time.Duration
		for range 7 {
			start := time.Now()
			if err := run(); err != nil {
				b.Fatal(err)
			}
			took = append(took, time.Since(start))
		}
		slices.Sort(took)
		return took[len(took)/2]
	}
	var from []int64
	b.Logf("%-22s %v", "firstIDsFrom (33)", median(func() error {
		from, err = core.FirstIDsFrom(ctx, d.Pool, times...)
		return err
	}))
	daysFrom := from[3:]
	for _, q := range []struct {
		name string
		sql  string
		args []any
	}{
		{"personChannels", core.PersonChannelsSQL, []any{person}},
		{"channelDays (30)", core.ChannelDaysSQL, []any{ids, daysFrom, from[2], from[1], from[0]}},
		{"openAsksByChannel", core.OpenAsksByChannelSQL, []any{ids}},
		{"activity (30)", core.ActivitySQL, []any{ids, daysFrom[0]}},
		{"doneDays (30)", core.DoneDaysSQL, []any{ids, days, days[0]}},
		{"authors (7 days)", core.AuthorsSQL, []any{ids, from[1], core.OverviewAuthors}},
		{"asks", core.AsksSQL, []any{ids, from[1], times[1]}},
		{"seenAgents", core.SeenAgentsSQL, []any{times[0]}},
	} {
		b.Logf("%-22s %v", q.name, median(func() error {
			rows, err := d.Pool.Query(ctx, q.sql, q.args...)
			if err != nil {
				return err
			}
			for rows.Next() {
			}
			return rows.Err()
		}))
	}

	b.Run("PersonOverview", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.PersonOverview(ctx, person); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("PersonChannels", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.PersonChannels(ctx, person); err != nil {
				b.Fatal(err)
			}
		}
	})
}
