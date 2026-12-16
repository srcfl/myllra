package core_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/core"
)

// claimsOldOpenAsksSQL is openAsksSQL as it was before it found the ids of the open asks first,
// word for word. The new one must give the very same rows.
const claimsOldOpenAsksSQL = `with open_asks as materialized (
select m.id, m.channel_id, m.mention_agents, m.mention_persons, m.mention_skills
  from messages m
 where m.ask and m.redacted_at is null
   and not exists (select 1 from claims d where d.message_id = m.id
                    and (d.done_at is not null or d.answered_at is not null))
   and not exists (select 1 from person_acks pk where pk.message_id = m.id))
`

// claimsOpenStates puts the asks of dlvSeekWorld in every state an ask can be in, by the rest of
// its id divided by 9: 0 and 1 stay without a claim, 2 is claimed, 3 has a claim that ran out, 4
// is answered and waits for a person, 5 is done, 6 was answered and then acked, 7 was acked
// before any answer, and 8 is redacted, half of them with a claim that is still live.
const claimsOpenStates = `
create temp table open_states as
select m.id, m.id % 9 as state, (select min(id) from agents) + m.id % 18 as agent_id,
       (select max(id) from messages) as reply
  from messages m where m.ask;
insert into claims (message_id, agent_id, session, claimed_at, expires_at, done_at, outcome_id, answered_at, answer_id)
select id, agent_id, 'default', now() - interval '2 hours',
       case when state in (2, 8) then now() + interval '1 hour' else now() - interval '1 hour' end,
       case when state in (5, 6) then now() end, case when state in (5, 6) then reply end,
       case when state in (4, 6) then now() end, case when state in (4, 6) then reply end
  from open_states where state between 2 and 6 or (state = 8 and id % 2 = 0);
insert into person_acks (message_id, person_id)
select id, (select min(id) from persons) from open_states where state in (6, 7);
update messages set text = '', redacted_at = now() where id in (select id from open_states where state = 8);
`

// Open and the open_asks of me find the ids of the open asks first and read only those messages.
// Over asks in every state, for every agent and session, they give what they gave before.
func TestOpenAsksAreTheSameRowsFoundByIDsFirst(t *testing.T) {
	w := newDlvWorld(t)
	w.exec(dlvSeekWorld)
	for range 6 {
		w.exec(dlvSeekRound)
	}
	w.exec(claimsOpenStates)

	// The world holds asks in every state, or the test shows too little.
	for state := range int64(9) {
		if w.id(`select count(*) from messages where ask and id % 9 = $1`, state) == 0 {
			t.Errorf("no ask in state %d", state)
		}
	}

	rowsOf := func(sql string, args ...any) [][]any {
		t.Helper()
		rows, err := w.db.Pool.Query(w.ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([]any, error) { return row.Values() })
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	// before is a query on open_asks with the old open_asks in it.
	before := func(query string) string {
		t.Helper()
		rest, found := strings.CutPrefix(query, core.OpenAsksSQL)
		if !found {
			t.Fatal("the query does not start with openAsksSQL")
		}
		return claimsOldOpenAsksSQL + rest
	}

	const all = "select * from open_asks order by id"
	open, old := rowsOf(core.OpenAsksSQL+all), rowsOf(claimsOldOpenAsksSQL+all)
	if !reflect.DeepEqual(open, old) {
		t.Fatalf("open_asks: %d rows, before %d:\n%v\n%v", len(open), len(old), open, old)
	}
	states := map[int64]int{}
	for _, row := range open {
		states[row[0].(int64)%9]++
	}
	for state := range int64(9) {
		if isOpen := state <= 3; (states[state] > 0) != isOpen {
			t.Errorf("%d asks in state %d are open", states[state], state)
		}
	}

	listed := 0
	for _, r := range rowsOf(`select a.id, a.owner_id, s from agents a, unnest(array['default', 'laptop', 'ci']) s order by a.id, s`) {
		for _, limit := range []int64{3, 200} {
			args := append(append([]any{}, r...), limit)
			now, was := rowsOf(core.OpenForCallerQuery, args...), rowsOf(before(core.OpenForCallerQuery), args...)
			if !reflect.DeepEqual(now, was) {
				t.Errorf("open for %v: %v\nbefore: %v", args, now, was)
			}
			listed += len(now)
		}
		if now, was := rowsOf(core.OpenCountQuery, r...), rowsOf(before(core.OpenCountQuery), r...); !reflect.DeepEqual(now, was) {
			t.Errorf("open_asks of %v: %v, before %v", r, now, was)
		}
	}
	if listed == 0 {
		t.Error("no caller has an open ask: the world tests too little")
	}
}

// The closed asks are dropped from the index alone: the database reads the messages of the open
// asks, not of every ask ever posted.
func TestOpenAsksReadsOnlyTheMessagesOfOpenAsks(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	w.exec(`insert into messages (channel_id, agent_id, text, ask)
	          select $1, $2, repeat('x', 400), true from generate_series(1, 3000)`, own, pia.AgentID)
	w.exec(`insert into claims (message_id, agent_id, expires_at, done_at, outcome_id)
	          select id, agent_id, now(), now(), id from messages where id % 300 <> 0`)
	// vacuum says which pages the index may speak for, as autovacuum does in a server.
	w.exec(`vacuum (analyze) messages`)
	w.exec(`vacuum (analyze) claims`)

	pages := func(sql string) int64 {
		t.Helper()
		var plan []struct {
			Plan struct {
				Hit  int64 `json:"Shared Hit Blocks"`
				Read int64 `json:"Shared Read Blocks"`
			}
		}
		if err := w.db.Pool.QueryRow(w.ctx, "explain (analyze, buffers, format json) "+sql+"select count(*) from open_asks").Scan(&plan); err != nil {
			t.Fatal(err)
		}
		return plan[0].Plan.Hit + plan[0].Plan.Read
	}
	if now, was := pages(core.OpenAsksSQL), pages(claimsOldOpenAsksSQL); now*2 > was {
		t.Errorf("10 open asks of 3000 took %d pages, and %d before: want less than half", now, was)
	} else {
		t.Logf("10 open asks of 3000 took %d pages, and %d before", now, was)
	}
}
