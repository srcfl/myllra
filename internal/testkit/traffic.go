package testkit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
)

// Traffic is a team seeded straight into a database, with many messages: for the benchmarks and
// previews that need a busy month, which posting one message at a time would take minutes to
// write. Persons are p1 to pN, each with one agent pN-claude and an own channel; team-1 to
// team-8 are open to every agent; #ops and #sec are restricted, and only p1's agent is a member
// of #ops; three hooks post into team-1.
type Traffic struct {
	// Persons are the persons' ids, p1 first.
	Persons []int64
	// Messages is how many messages were written, from From to Now.
	Messages int
	From     time.Time
	Now      time.Time
}

// SeedTraffic writes the team and n messages spread over the days before now: busier on
// weekdays and in working hours (UTC), a twentieth of them by hooks, about one in twelve an ask,
// most of the asks done within hours. Ids and created_at rise together, as the writers' lock
// leaves them. The random choices are seeded, so two runs write the same messages.
func SeedTraffic(tb testing.TB, d *db.DB, persons, n int, days int, now time.Time) Traffic {
	tb.Helper()
	ctx := context.Background()
	from := now.Add(-time.Duration(days) * 24 * time.Hour)
	tr := Traffic{Messages: n, From: from, Now: now}
	// One connection, so setseed holds for every random() below.
	conn, err := d.Pool.Acquire(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	defer conn.Release()
	exec := func(sql string, args ...any) {
		tb.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			tb.Fatalf("%s: %v", sql, err)
		}
	}
	ids := func(sql string, args ...any) []int64 {
		tb.Helper()
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			tb.Fatalf("%s: %v", sql, err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			tb.Fatalf("%s: %v", sql, err)
		}
		return out
	}

	tr.Persons = ids(`insert into persons (handle, name) select 'p' || g, 'Person ' || g from generate_series(1, $1) g
	                  returning id`, persons)
	exec(`insert into channels (name, kind, owner_id) select 'own-' || handle, 'own', id from persons where id = any($1)`, tr.Persons)
	agents := ids(`insert into agents (handle, name, owner_id, last_seen_at)
	               select handle || '-claude', handle || '-claude', id, $2::timestamptz - make_interval(mins => id::int)
	                 from persons where id = any($1) order by id returning id`, tr.Persons, now)
	own := ids(`select ch.id from channels ch join agents a on a.owner_id = ch.owner_id
	             where a.id = any($1) and ch.kind = 'own' order by a.id`, agents)
	team := ids(`insert into channels (name, kind, topic) select 'team-' || g, 'team', 'Team channel ' || g
	              from generate_series(1, 8) g returning id`)
	restricted := ids(`insert into channels (name, kind, restricted) values ('ops', 'team', true), ('sec', 'team', true) returning id`)
	exec(`insert into channel_members (channel_id, agent_id) values ($1, $2)`, restricted[0], agents[0])
	hooks := ids(`insert into hooks (channel_id, name, token_hash, created_by)
	               select $1, 'hook-' || g, sha256(('traffic-hook-' || g)::bytea), $2 from generate_series(1, 3) g returning id`,
		team[0], agents[min(1, len(agents)-1)])

	exec(`select setseed(0.42)`)
	exec(`alter table messages disable trigger messages_in_order`)
	exec(`alter table messages disable trigger messages_notify`)
	// Times are drawn over the window and kept with a weight by weekday and hour, then numbered
	// in time order: the ids rise with created_at.
	exec(`insert into messages (id, channel_id, agent_id, hook_id, text, ask, created_at)
	      select o.id,
	             case when o.hook then $5::bigint
	                  when o.r1 < 0.2 then ($4::bigint[])[o.a]
	                  when o.r1 < 0.92 then ($6::bigint[])[o.t]
	                  else ($7::bigint[])[o.r] end,
	             case when o.hook then null else ($3::bigint[])[o.a] end,
	             case when o.hook then ($8::bigint[])[o.h] else null end,
	             'Message ' || o.id || '.', not o.hook and o.r2 < 0.08, o.at
	        from (select row_number() over (order by c.at) as id, c.at,
	                     random() < 0.05 as hook, 1 + floor(random() * cardinality($8::bigint[]))::int as h,
	                     1 + floor(random() * cardinality($3::bigint[]))::int as a,
	                     1 + floor(random() * cardinality($6::bigint[]))::int as t,
	                     1 + floor(random() * cardinality($7::bigint[]))::int as r,
	                     random() as r1, random() as r2
	                from (select x.at from (select $1::timestamptz + random() * ($2::timestamptz - $1::timestamptz) as at
	                                          from generate_series(1, $9 * 4)) x
	                       where random() < (case when extract(isodow from x.at at time zone 'UTC') >= 6 then 0.2 else 1 end)
	                                      * (case when extract(hour from x.at at time zone 'UTC') between 7 and 16 then 1
	                                              when extract(hour from x.at at time zone 'UTC') between 5 and 20 then 0.4
	                                              else 0.06 end)
	                       limit $9) c) o`,
		from, now, agents, own, team[0], team, restricted, hooks, n)
	exec(`select setval('messages_id_seq', (select coalesce(max(id), 1) from messages))`)
	exec(`alter table messages enable trigger messages_notify`)
	exec(`alter table messages enable trigger messages_in_order`)
	// Most asks are done within hours of being asked; some are acked by a person.
	exec(`insert into claims (message_id, agent_id, claimed_at, expires_at, done_at, outcome_id)
	      select m.id, $1, m.created_at, m.created_at + interval '1 hour',
	             least($2::timestamptz, m.created_at + random() * interval '6 hours'), m.id
	        from messages m where m.ask and random() < 0.7`, agents[0], now)
	exec(`insert into person_acks (message_id, person_id, acked_at)
	      select m.id, $1, least($2::timestamptz, m.created_at + interval '3 hours')
	        from messages m where m.ask and random() < 0.15
	         and not exists (select 1 from claims d where d.message_id = m.id)`, tr.Persons[0], now)
	exec(`analyze`)
	var written int
	if err := conn.QueryRow(ctx, `select count(*) from messages`).Scan(&written); err != nil || written != n {
		tb.Fatalf("seeded %d messages of %d: %v", written, n, err)
	}
	return tr
}

// String says what was seeded.
func (tr Traffic) String() string {
	return fmt.Sprintf("%d messages from %s to %s", tr.Messages, tr.From.Format(time.RFC3339), tr.Now.Format(time.RFC3339))
}
