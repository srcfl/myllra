package core_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

// chartWorld is the overview world with a busy few days set at known times: what alice may read,
// what only bob may read, carol's own channel (her one agent removed), a hook, and dana of a
// partner organisation, whose agent is a member of the partner channel.
type chartWorld struct {
	overviewWorld
	now  time.Time
	dana *core.Caller
}

// at is a time on a day of December 2026 (or a whole date), in UTC.
func at(date, hhmm string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", date+" "+hhmm)
	if err != nil {
		panic(err)
	}
	return t
}

func newChartWorld(t *testing.T) chartWorld {
	w := chartWorld{overviewWorld: newOverviewWorld(t), now: at("2026-12-10", "15:30")} // a Thursday
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id`)
	w.dana = w.agent("acme-agent", w.person("dana", &org))
	partner := w.id(`insert into channels (name, kind, partner_org_id, restricted) values ('partner:acme', 'partner', $1, true)
	                 returning id`, org)
	w.exec(`insert into channel_members (channel_id, agent_id) values ($1, $2)`, partner, w.dana.AgentID)
	general := w.id(`select id from channels where name = 'general'`)
	hook := w.id(`insert into hooks (channel_id, name, token_hash, created_by) values ($1, 'grafana', sha256('grafana'::bytea), $2)
	              returning id`, general, w.alice.AgentID)

	// Each message is written in time order and given its time afterwards, as the writers' lock
	// would have: ids and times rise together.
	var ids []int64
	var times []time.Time
	add := func(id int64, when time.Time) {
		ids = append(ids, id)
		times = append(times, when)
	}
	done := func(by *core.Caller, ask int64, when time.Time) {
		t.Helper()
		if _, err := w.s.Claim(w.ctx, by, ask, api.ClaimRequest{}); err != nil {
			t.Fatal(err)
		}
		d, err := w.s.Done(w.ctx, by, ask, api.DoneRequest{Text: "Done."})
		if err != nil {
			t.Fatal(err)
		}
		add(d.Message.ID, when)
	}
	add(w.say(w.alice, "general", "Older than 30 days.").ID, at("2026-10-31", "12:00"))
	add(w.say(w.alice, "general", "The first of the 30 days.").ID, at("2026-11-11", "00:00"))
	add(w.say(w.alice, "general", "Tuesday.").ID, at("2026-12-08", "09:10"))
	a1 := w.ask(w.alice, "general", "Who takes this?").ID
	add(a1, at("2026-12-08", "09:20"))
	add(w.say(w.bob, "own", "Bob's own.").ID, at("2026-12-08", "09:30"))
	add(w.say(w.bob, "ops", "Ops only.").ID, at("2026-12-08", "10:00"))
	add(w.id(`insert into messages (channel_id, hook_id, text) values ($1, $2, 'Alert.') returning id`, general, hook),
		at("2026-12-08", "11:00"))
	add(w.id(`insert into messages (channel_id, agent_id, text) values ($1, $2, 'From the partner.') returning id`, partner, w.dana.AgentID),
		at("2026-12-08", "12:00"))
	acked := w.ask(w.alice, "own", "A note to self?").ID
	add(acked, at("2026-12-09", "12:00"))
	add(w.say(w.alice, "own", "Late.").ID, at("2026-12-09", "23:59"))
	add(w.id(`insert into messages (channel_id, agent_id, text)
	          select id, $1, 'Carol before her agent went.' from channels where name = 'own-carol' returning id`, w.carol.AgentID),
		at("2026-12-10", "07:00"))
	add(w.say(w.bob, "general", "Morning.").ID, at("2026-12-10", "08:00"))
	a8 := w.ask(w.bob, "own", "Bob's own ask.").ID
	add(a8, at("2026-12-10", "08:05"))
	done(w.bob, a8, at("2026-12-10", "08:30"))
	a9 := w.ask(w.bob, "ops", "An ops ask.").ID
	add(a9, at("2026-12-10", "09:00"))
	done(w.bob, a9, at("2026-12-10", "09:30"))
	done(w.bob, a1, at("2026-12-10", "10:00"))
	w.exec(`insert into person_acks (message_id, person_id, acked_at) values ($1, $2, $3)`, acked, w.alice.OwnerID, at("2026-12-10", "11:00"))

	w.exec(`alter table messages disable trigger messages_append_only`)
	w.exec(`update messages m set created_at = x.at from unnest($1::bigint[], $2::timestamptz[]) as x(id, at) where m.id = x.id`, ids, times)
	w.exec(`alter table messages enable trigger messages_append_only`)
	w.exec(`update claims d set done_at = m.created_at from messages m where m.id = d.outcome_id`)
	if n := w.id(`select count(*) from messages`); n != int64(len(ids)) {
		t.Fatalf("%d messages, %d given a time", n, len(ids))
	}
	now := w.now
	w.s.Now = func() time.Time { return now }
	return w
}

func (w chartWorld) overview(c *core.Caller) core.PersonOverview {
	w.t.Helper()
	o, err := w.s.PersonOverview(w.ctx, c.OwnerID)
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

// dayTexts are the days of an overview that hold anything, by their date.
func dayTexts(o core.PersonOverview) map[string]string {
	out := map[string]string{}
	for _, d := range o.Days {
		if d.Count+d.Asks+d.Authors+d.Done > 0 {
			out[d.Day.Format("01-02")] = fmt.Sprintf("%d messages, %d asks, %d authors, %d done", d.Count, d.Asks, d.Authors, d.Done)
		}
	}
	return out
}

// hourCells are the weekday and hour cells of an overview that hold anything.
func hourCells(o core.PersonOverview) map[string]int64 {
	out := map[string]int64{}
	for day, row := range o.Hours {
		for hour, n := range row {
			if n > 0 {
				out[fmt.Sprintf("%s %02d", []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}[day], hour)] = n
			}
		}
	}
	return out
}

func sparks(channels []core.PersonChannel) map[string][]int64 {
	out := map[string][]int64{}
	for _, ch := range channels {
		out[ch.Name] = ch.Days
	}
	return out
}

func sameMap[V comparable](t *testing.T, what string, got, want map[string]V) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s:\n got %v\nwant %v", what, got, want)
		return
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s:\n got %v\nwant %v", what, got, want)
			return
		}
	}
}

// spark is 14 days of counts, all 0 but the ones given by day of December: the 14 days are
// November 27 to December 10, so December d is the (d+3)th.
func spark(counts map[int]int64) []int64 {
	out := make([]int64, core.SparkDays)
	for day, n := range counts {
		out[day+3] = n
	}
	return out
}

// The charts count by day, by weekday and hour and by channel only what the person's live agents
// may read: another person's own channel, a restricted channel they are no member of and a
// partner channel count in no total, day, hour or channel of theirs, and neither do the asks
// done there. The days are UTC days, today so far; the weekday and hour counts take the last 28
// of them. A person whose only agent was removed, and a partner organisation's person, get no
// day, hour or channel at all.
func TestTheChartsCountOnlyWhatTheAgentsMayRead(t *testing.T) {
	w := newChartWorld(t)

	o := w.overview(w.alice)
	if len(o.Days) != core.OverviewDays || !o.Days[0].Day.Equal(at("2026-11-11", "00:00")) || !o.Days[29].Day.Equal(at("2026-12-10", "00:00")) {
		t.Fatalf("alice's days %+v", o.Days)
	}
	sameMap(t, "alice's days", dayTexts(o), map[string]string{
		"11-11": "1 messages, 0 asks, 1 authors, 0 done",
		"12-08": "3 messages, 1 asks, 2 authors, 0 done", // alice-claude and the hook
		"12-09": "2 messages, 1 asks, 1 authors, 0 done",
		"12-10": "2 messages, 0 asks, 1 authors, 2 done", // bob's done of her ask, and her own ack
	})
	// The first of the 30 days is not among the last 28.
	sameMap(t, "alice's hours", hourCells(o), map[string]int64{"Tue 09": 2, "Tue 11": 1, "Wed 12": 1, "Wed 23": 1, "Thu 08": 1, "Thu 10": 1})
	if o.Day != 3 || o.Week != 7 || o.Month != 8 {
		t.Errorf("alice: %d, %d, %d", o.Day, o.Week, o.Month)
	}
	sameMap(t, "alice's channels", func() map[string]string {
		out := map[string]string{}
		for name, d := range sparks(o.Channels) {
			out[name] = fmt.Sprint(d)
		}
		return out
	}(), map[string]string{
		"general":   fmt.Sprint(spark(map[int]int64{8: 3, 10: 2})),
		"own-alice": fmt.Sprint(spark(map[int]int64{9: 2})),
	})
	channels, err := w.s.PersonChannels(w.ctx, w.alice.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if got := sparks(channels); len(got) != 2 || !slices.Equal(got["general"], spark(map[int]int64{8: 3, 10: 2})) ||
		!slices.Equal(got["own-alice"], spark(map[int]int64{9: 2})) || channels[0].Week != 5 || channels[1].Week != 2 {
		t.Errorf("alice's channel list %v, %+v", got, channels)
	}

	o = w.overview(w.bob)
	sameMap(t, "bob's days", dayTexts(o), map[string]string{
		"11-11": "1 messages, 0 asks, 1 authors, 0 done",
		"12-08": "5 messages, 1 asks, 3 authors, 0 done",
		"12-10": "6 messages, 2 asks, 1 authors, 3 done",
	})
	sameMap(t, "bob's hours", hourCells(o), map[string]int64{"Tue 09": 3, "Tue 10": 1, "Tue 11": 1, "Thu 08": 3, "Thu 09": 2, "Thu 10": 1})
	if o.Day != 6 || o.Week != 11 || o.Month != 12 {
		t.Errorf("bob: %d, %d, %d", o.Day, o.Week, o.Month)
	}
	if got := sparks(o.Channels); len(got) != 3 || !slices.Equal(got["ops"], spark(map[int]int64{8: 1, 10: 2})) ||
		!slices.Equal(got["own-bob"], spark(map[int]int64{8: 1, 10: 2})) {
		t.Errorf("bob's channels %v", got)
	}

	for _, c := range []*core.Caller{w.carol, w.dana} {
		o := w.overview(c)
		if len(o.Channels) != 0 || o.Days != nil || o.Hours != ([7][24]int64{}) || o.Month != 0 || o.Authors != nil {
			t.Errorf("%s: %+v", c.OwnerHandle, o)
		}
		if channels, err := w.s.PersonChannels(w.ctx, c.OwnerID); err != nil || len(channels) != 0 {
			t.Errorf("%s's channels %v, %v", c.OwnerHandle, channels, err)
		}
	}

	// A day on, today is a new day with nothing in it yet, and the first day has gone.
	w.s.Now = func() time.Time { return w.now.Add(24 * time.Hour) }
	o = w.overview(w.alice)
	if d := o.Days[29]; !d.Day.Equal(at("2026-12-11", "00:00")) || d.Count+d.Asks+d.Authors+d.Done != 0 {
		t.Errorf("a day on, today: %+v", d)
	}
	if _, ok := dayTexts(o)["11-11"]; ok || o.Month != 7 {
		t.Errorf("a day on: %v, %d", dayTexts(o), o.Month)
	}
	sameMap(t, "alice's hours a day on", hourCells(o), map[string]int64{"Tue 09": 2, "Tue 11": 1, "Wed 12": 1, "Wed 23": 1, "Thu 08": 1, "Thu 10": 1})
}
