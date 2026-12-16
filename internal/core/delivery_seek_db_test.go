package core_test

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

// A look over a long range seeks through indexes (seekSQL) instead of judging every message
// (scanSQL). The two must find the very same rows: these tests hold them against each other,
// and scanSQL against the scan as it was before seeking came.

// dlvOldScanSQL is scanSQL as it was before seekSQL, word for word.
const dlvOldScanSQL = `
select m.id,
       (ch.kind = 'own' and (not d.is_directed or d.direct_mention or d.direct_skill or d.direct_reply)) as own,
       d.direct_mention as mention,
       d.direct_skill as skill,
       (agent_follows($2, m.channel_id, ch.kind) and (d.is_watcher or not d.is_directed)) as follow,
       d.direct_reply as reply
  from messages m
  join channels ch on ch.id = m.channel_id
  cross join lateral (
      select ($2 = any(m.mention_agents)
              or ($3 = any(m.mention_persons)
                  and exists (select 1 from persons po
                               where po.id = $3
                                 and (po.default_agent_id = $2 or po.default_agent_id is null)))) as direct_mention,
             session_has_skill($2, $4, m.mention_skills) as direct_skill,
             exists (select 1 from messages p
                      where p.id = m.reply_to and p.agent_id = $2 and p.session = $4) as direct_reply,
             (cardinality(m.mention_agents) > 0
              or cardinality(m.mention_persons) > 0
              or cardinality(m.mention_skills) > 0
              or (m.reply_to is not null and not m.ask)) as is_directed,
             exists (select 1 from agents wa where wa.id = $2 and wa.follows_all) as is_watcher
  ) d
 where m.id > $1 and m.id <= $5
   and ($7 or not m.untrusted_external)
   and agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted)
   and (m.agent_id is distinct from $2 or m.session <> $4)
   and ((ch.kind = 'own' and not d.is_directed)
        or d.direct_mention
        or d.direct_skill
        or (agent_follows($2, m.channel_id, ch.kind) and (d.is_watcher or not d.is_directed))
        or d.direct_reply)
 order by m.id
 limit $6
`

func TestDlvTheScanIsWordForWordTheOldOne(t *testing.T) {
	if got, want := strings.Join(strings.Fields(core.ScanSQL), " "), strings.Join(strings.Fields(dlvOldScanSQL), " "); got != want {
		t.Errorf("scanSQL changed:\n%s\nwas:\n%s", got, want)
	}
}

// dlvSeekWorld fills a database with persons of the host and of two partner organisations, own,
// team and partner channels (restricted ones too), follows (of channels the agent cannot see
// as well), follows_all watchers, default agents, skills, hooks, and some 1500 messages:
// mentions of agents, persons and skills, replies, asks, untrusted_external and redactions.
// random() is seeded, so the world is the same each run.
const dlvSeekWorld = `
select setseed(0.17);
insert into partner_orgs (slug, name) values ('acme', 'Acme'), ('globex', 'Globex');
insert into persons (handle, name, partner_org_id)
select 'sp' || i, 'P' || i, case i when 5 then (select id from partner_orgs where slug = 'acme')
                                  when 6 then (select id from partner_orgs where slug = 'globex') end
  from generate_series(1, 6) i;
insert into agents (handle, name, owner_id, scopes, expires_at)
select 'sa' || p.id || '-' || k, 'A', p.id,
       case when p.partner_org_id is null then '{read,write}'::text[] else '{read,write}'::text[] end,
       case when p.partner_org_id is null then null else now() + interval '30 days' end
  from persons p cross join generate_series(1, 3) k order by p.id, k;
update persons p set default_agent_id = (select min(a.id) from agents a where a.owner_id = p.id)
 where p.handle in ('sp1', 'sp3', 'sp5');
update agents set follows_all = true
 where id in (select min(a.id) + 1 from agents a join persons p on p.id = a.owner_id
               where p.handle in ('sp2', 'sp5') group by p.id);
insert into channels (name, kind, owner_id) select 'own-' || handle, 'own', id from persons order by id;
insert into channels (name, kind, restricted)
values ('s-general', 'team', false), ('s-alarms', 'team', false), ('s-dev', 'team', false),
       ('s-sec', 'team', true), ('s-quiet', 'team', false);
insert into channels (name, kind, partner_org_id, restricted)
select 'partner:' || slug, 'partner', id, slug = 'globex' from partner_orgs order by id;
insert into channel_members (channel_id, agent_id)
select c.id, a.id from channels c, agents a
 where (c.name = 's-sec' and a.id % 3 = 0) or (c.name = 'partner:globex' and a.id % 4 = 1);
insert into follows (agent_id, channel_id)
select a.id, c.id from agents a, channels c where random() < 0.25 on conflict do nothing;
insert into skills (agent_id, session, name)
select a.id, s, k from agents a, unnest(array['default', 'laptop']) s, unnest(array['printer', 'gpu']) k
 where random() < 0.2;
insert into hooks (channel_id, name, token_hash, created_by)
select c.id, 'h', sha256(c.name::bytea), (select min(id) from agents)
  from channels c where c.name in ('s-alarms', 'partner:acme');

create temp table seek_authors as
select c.id as channel_id, c.name, a.id as agent_id, h.id as hook_id,
       row_number() over (partition by c.id order by a.id) as n,
       count(*) over (partition by c.id) as k
  from channels c
  join agents a on true
  join persons p on p.id = a.owner_id
  left join hooks h on h.channel_id = c.id
 where (c.kind = 'own' and a.owner_id = c.owner_id)
    or (c.kind = 'team' and p.partner_org_id is null)
    or (c.kind = 'partner' and (p.partner_org_id is null or p.partner_org_id = c.partner_org_id));
create temp table seek_channels as
select c.id, sum(w) over (order by c.id) / sum(w) over () as hi, (sum(w) over (order by c.id) - w) / sum(w) over () as lo
  from (select id, case when name in ('s-general', 's-alarms') then 6
                        when name in ('own-sp1', 's-dev', 'partner:acme') then 3
                        when name = 's-quiet' then 0.1 else 1 end::float8 as w from channels) c;
`

// dlvSeekRound adds 250 messages, 50 of them replies to messages already there.
const dlvSeekRound = `
with draw as (
    select g, random() as rc, random() as ra, random() as rs, random() as rm, random() as rx,
           random() as ry, random() as rh, random() as rk
      from generate_series(1, 200) g
)
insert into messages (channel_id, agent_id, hook_id, session, text, ask, mention_agents,
                      mention_persons, mention_skills, untrusted_external, waits_for_person)
select c.id,
       case when au.hook_id is not null and d.rh < 0.5 then null else au.agent_id end,
       case when au.hook_id is not null and d.rh < 0.5 then au.hook_id end,
       case when au.hook_id is not null and d.rh < 0.5 then ''
            else (array['default', 'laptop', 'ci'])[1 + floor(d.rs * 3)::int] end,
       'm' || d.g, d.rk < 0.1,
       case when d.rm < 0.08 then array[(select min(id) from agents) + floor(d.rx * 18)::bigint]
            when d.rm < 0.10 then array[(select min(id) from agents) + floor(d.rx * 18)::bigint,
                                        (select min(id) from agents) + floor(d.ry * 18)::bigint]
            else '{}' end,
       case when d.rm >= 0.10 and d.rm < 0.14 then array[(select min(id) from persons) + floor(d.rx * 6)::bigint]
            else '{}' end,
       case when d.rm >= 0.14 and d.rm < 0.18 then array[(array['printer', 'gpu', 'nobody'])[1 + floor(d.ry * 3)::int]]
            else '{}' end,
       c.id = (select id from channels where name = 'partner:acme') and d.ry < 0.4,
       d.rk < 0.1 and d.rm >= 0.10 and d.rm < 0.14
  from draw d
  join seek_channels c on d.rc >= c.lo and d.rc < c.hi
  join seek_authors au on au.channel_id = c.id and au.n = 1 + floor(d.ra * au.k)::int
 order by d.g;
insert into messages (channel_id, agent_id, session, text, ask, reply_to, mention_agents)
select p.channel_id, au.agent_id,
       (array['default', 'laptop', 'ci'])[1 + floor(random() * 3)::int],
       're', random() < 0.2, p.id,
       case when random() < 0.1 then array[(select min(id) from agents) + floor(random() * 18)::bigint] else '{}' end
  from (select id, channel_id from messages order by random() limit 50) p
  join lateral (select a.agent_id from seek_authors a where a.channel_id = p.channel_id and a.agent_id is not null
                 order by random() limit 1) au on true;
`

func TestDlvASeekFindsWhatTheScanFinds(t *testing.T) {
	w := newDlvWorld(t)
	w.exec(dlvSeekWorld)
	for range 6 {
		w.exec(dlvSeekRound)
	}
	w.exec(`update messages set text = '', redacted_at = now() where id % 37 = 0`)
	w.exec(`analyze`)
	top := w.newest()

	rows, err := w.db.Pool.Query(w.ctx, `select a.id, a.owner_id, s.session from agents a
	   cross join lateral (select session from messages m where m.agent_id = a.id
	                       union select session from skills k where k.agent_id = a.id
	                       union select 'default' union select 'elsewhere') s
	   order by a.id, s.session`)
	if err != nil {
		t.Fatal(err)
	}
	readers, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.Reader, error) {
		r := core.Reader{AllowUntrustedExternal: true}
		return r, row.Scan(&r.AgentID, &r.OwnerID, &r.Session)
	})
	if err != nil {
		t.Fatal(err)
	}

	look := func(r core.Reader, cursor int64, limit uint32, seekOver int64) core.Look {
		t.Helper()
		found, err := core.LookAboveSeekingOver(w.ctx, w.db.Pool, r, cursor, limit, seekOver)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	same := func(r core.Reader, cursor int64, limit uint32) core.Look {
		t.Helper()
		scanned, sought := look(r, cursor, limit, math.MaxInt64), look(r, cursor, limit, 0)
		if !reflect.DeepEqual(scanned, sought) {
			t.Fatalf("agent %d session %q above %d, limit %d, untrusted %v:\nscan %v more %v\nseek %v more %v",
				r.AgentID, r.Session, cursor, limit, r.AllowUntrustedExternal,
				dlvHits(scanned), scanned.More, dlvHits(sought), sought.More)
		}
		return scanned
	}
	reasons := map[api.Why]int{}
	count := func(l core.Look) {
		for _, m := range l.Messages {
			for _, why := range m.Why {
				reasons[why]++
			}
		}
	}
	for _, r := range readers {
		for _, cursor := range []int64{0, top / 2, top - 3} {
			for _, limit := range []uint32{1, 100} {
				count(same(r, cursor, limit))
			}
		}
		r.AllowUntrustedExternal = false
		same(r, 0, 20)
		// A catch-up, as wait with ack goes: on from the last message each time.
		r.AllowUntrustedExternal = true
		for cursor, rounds := int64(0), 0; cursor < top && rounds < 15; rounds++ {
			got := same(r, cursor, 20)
			if len(got.Messages) == 0 {
				break
			}
			cursor = got.Messages[len(got.Messages)-1].ID
		}
	}
	// A wake-up's look at one message finds what the scan finds of it. Each reader takes every
	// 40th message, from a start of its own, so that all are judged.
	one := func(sql string, r core.Reader, id int64) string {
		t.Helper()
		rows, err := w.db.Pool.Query(w.ctx, sql, id-1, r.AgentID, r.OwnerID, r.Session, id, int64(2), r.AllowUntrustedExternal)
		if err != nil {
			t.Fatal(err)
		}
		found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
			values, err := row.Values()
			return fmt.Sprint(values), err
		})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(found, " ")
	}
	hits := 0
	for i, r := range readers {
		r.AllowUntrustedExternal = i%3 != 0
		for id := int64(1 + i%40); id <= top; id += 40 {
			scanned := one(core.ScanSQL, r, id)
			if got := one(core.OneSQL, r, id); got != scanned {
				t.Fatalf("agent %d session %q message %d: one finds %q, the scan %q", r.AgentID, r.Session, id, got, scanned)
			}
			if scanned != "" {
				hits++
			}
		}
	}
	if hits == 0 {
		t.Error("no single message reached a reader: the world tests too little")
	}
	for _, why := range []api.Why{api.WhyOwn, api.WhyMention, api.WhySkill, api.WhyFollow, api.WhyReply} {
		if reasons[why] == 0 {
			t.Errorf("no look found a message for %s: the world tests too little", why)
		}
	}
}

// dlvHits shows what a look found: each id with its reasons.
func dlvHits(l core.Look) []string {
	out := []string{}
	for _, m := range l.Messages {
		hit := strconv.FormatInt(m.ID, 10)
		for _, why := range m.Why {
			hit += ":" + string(why)
		}
		out = append(out, hit)
	}
	return out
}
