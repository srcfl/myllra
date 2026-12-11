package core_test

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

// The first message id at or after a time, found by a binary search over the primary key, splits
// the messages there: older ones below it, the rest from it on. It holds across gaps in the ids,
// on the edges, and on a table without messages.
func TestFirstIDsFromSplitsTheMessagesByTime(t *testing.T) {
	w := newMsgWorld(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	ids, err := core.FirstIDsFrom(w.ctx, w.db.Pool, base, base.Add(time.Hour))
	if err != nil || !slices.Equal(ids, []int64{0, 0}) {
		t.Fatalf("an empty table: %v, %v", ids, err)
	}

	a := w.personWithAgent("fredrik", "fredrik-claude")
	for i := range 90 {
		w.say(a, "own", fmt.Sprintf("Message %d.", i))
	}
	// Every third message goes, so the ids have gaps, and the rest are an hour apart in id order,
	// as the writers' lock leaves them.
	w.exec(`alter table messages disable trigger messages_append_only`)
	w.exec(`delete from messages where id % 3 = 0`)
	w.exec(`update messages set created_at = $1::timestamptz + make_interval(hours => x.n::int)
              from (select id, row_number() over (order by id) as n from messages) x
             where x.id = messages.id`, base)
	w.exec(`alter table messages enable trigger messages_append_only`)

	var times []time.Time
	for _, h := range []int{-5, 0, 1, 2, 17, 30, 59, 60, 61, 100} {
		times = append(times, base.Add(time.Duration(h)*time.Hour), base.Add(time.Duration(h)*time.Hour+time.Minute))
	}
	ids, err = core.FirstIDsFrom(w.ctx, w.db.Pool, times...)
	if err != nil || len(ids) != len(times) {
		t.Fatalf("%v, %v", ids, err)
	}
	for i, at := range times {
		var older, newer, from, total int64
		if err := w.db.Pool.QueryRow(w.ctx, `select count(*) filter (where id >= $1 and created_at < $2),
                    count(*) filter (where id < $1 and created_at >= $2),
                    count(*) filter (where id >= $1), count(*) filter (where created_at >= $2)
               from messages`, ids[i], at).Scan(&older, &newer, &from, &total); err != nil {
			t.Fatal(err)
		}
		if older != 0 || newer != 0 || from != total {
			t.Errorf("%s: from id %d, %d older above it, %d newer below it, %d from it of %d", at, ids[i], older, newer, from, total)
		}
	}
}

// overviewWorld is alice and bob of the host organisation, #general that both read, #ops that
// only bob's agent is a member of, and carol, whose one agent was removed.
type overviewWorld struct {
	*msgWorld
	alice, bob, carol *core.Caller
}

func newOverviewWorld(t *testing.T) overviewWorld {
	w := overviewWorld{msgWorld: newMsgWorld(t)}
	w.alice = w.personWithAgent("alice", "alice-claude")
	w.bob = w.personWithAgent("bob", "bob-claude")
	w.carol = w.personWithAgent("carol", "carol-claude")
	w.exec(`update agents set removed_at = now() where id = $1`, w.carol.AgentID)
	w.channel(w.alice, "general")
	if _, err := w.s.CreateChannel(w.ctx, w.bob, api.CreateChannelRequest{Name: "ops", Restricted: true}); err != nil {
		t.Fatal(err)
	}
	return w
}

func names(channels []core.PersonChannel) []string {
	var out []string
	for _, ch := range channels {
		out = append(out, fmt.Sprintf("%s:%d:%d", ch.Name, ch.Week, ch.OpenAsks))
	}
	return out
}

// The overview counts the messages and asks of the channels the person's live agents may read,
// and nothing of another person's own channel or a restricted channel they are no member of;
// a removed agent counts for nothing. Its windows move with the clock.
func TestTheOverviewCountsWhatTheAgentsMayRead(t *testing.T) {
	w := newOverviewWorld(t)
	w.say(w.alice, "general", "One.")
	w.say(w.alice, "general", "Two.")
	ask := w.ask(w.alice, "general", "Who takes this?")
	w.ask(w.alice, "own", "A note to self?")
	w.say(w.alice, "own", "Another note.")
	w.say(w.bob, "general", "Three.")
	w.ask(w.bob, "ops", "Ops ask?")
	w.say(w.bob, "ops", "Ops talk.")
	w.say(w.bob, "own", "Bob's note.")
	if _, err := w.s.Claim(w.ctx, w.alice, ask.ID, api.ClaimRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.Done(w.ctx, w.alice, ask.ID, api.DoneRequest{Text: "Done it."}); err != nil {
		t.Fatal(err)
	}
	w.exec(`update agents set last_seen_at = now() - interval '1 hour' where handle in ('alice-claude', 'carol-claude')`)
	w.exec(`update agents set last_seen_at = now() - interval '25 hours' where handle = 'bob-claude'`)

	overview := func(c *core.Caller) core.PersonOverview {
		t.Helper()
		o, err := w.s.PersonOverview(w.ctx, c.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	days := func(o core.PersonOverview) (sum int64) {
		if len(o.Days) != core.OverviewDays {
			t.Fatalf("%d days", len(o.Days))
		}
		for _, d := range o.Days {
			sum += d.Count
		}
		return sum
	}
	authors := func(o core.PersonOverview) (out []string) {
		for _, a := range o.Authors {
			out = append(out, fmt.Sprintf("%s:%s:%s:%d", a.Kind, a.Name, a.Owner, a.Count))
		}
		return out
	}

	o := overview(w.alice)
	// #general: One, Two, the ask, Three and the outcome; own-alice: two.
	if got := names(o.Channels); !slices.Equal(got, []string{"general:5:0", "own-alice:2:1"}) {
		t.Errorf("alice's channels %v", got)
	}
	if o.Day != 7 || o.Week != 7 || o.Month != 7 || days(o) != 7 || o.Days[28].Count+o.Days[29].Count != 7 {
		t.Errorf("alice: %d %d %d, %+v", o.Day, o.Week, o.Month, o.Days)
	}
	if o.OpenAsks != 1 || o.AsksOpened != 2 || o.AsksDone != 1 {
		t.Errorf("alice's asks: %d open, %d asked, %d done", o.OpenAsks, o.AsksOpened, o.AsksDone)
	}
	if got := authors(o); !slices.Equal(got, []string{"agent:alice-claude:alice:6", "agent:bob-claude:bob:1"}) {
		t.Errorf("alice's authors %v", got)
	}
	if len(o.Seen) != 1 || o.Seen[0].Handle != "alice-claude" || o.Seen[0].Owner != "alice" {
		t.Errorf("seen %+v", o.Seen)
	}

	o = overview(w.bob)
	if got := names(o.Channels); !slices.Equal(got, []string{"general:5:0", "ops:2:1", "own-bob:1:0"}) {
		t.Errorf("bob's channels %v", got)
	}
	if o.Week != 8 || o.OpenAsks != 1 || o.AsksOpened != 2 || o.AsksDone != 1 {
		t.Errorf("bob: %d messages, asks %d %d %d", o.Week, o.OpenAsks, o.AsksOpened, o.AsksDone)
	}
	if got := authors(o); !slices.Equal(got, []string{"agent:alice-claude:alice:4", "agent:bob-claude:bob:4"}) {
		t.Errorf("bob's authors %v", got)
	}

	if o := overview(w.carol); len(o.Channels) != 0 || o.Month != 0 || o.Seen != nil || o.Days != nil || o.Hours != ([7][24]int64{}) {
		t.Errorf("carol: %+v", o)
	}

	// Eight days on, the messages are a week old; 31 days on, older than any window.
	start := time.Now()
	w.s.Now = func() time.Time { return start.Add(8 * 24 * time.Hour) }
	o = overview(w.alice)
	if o.Day != 0 || o.Week != 0 || o.Month != 7 || days(o) != 7 || o.Days[20].Count+o.Days[21].Count != 7 ||
		o.AsksOpened != 0 || o.AsksDone != 0 || o.OpenAsks != 1 || len(o.Authors) != 0 || len(o.Seen) != 0 {
		t.Errorf("a week on: %+v", o)
	}
	if got := names(o.Channels); !slices.Equal(got, []string{"general:0:0", "own-alice:0:1"}) {
		t.Errorf("a week on, alice's channels %v", got)
	}
	w.s.Now = func() time.Time { return start.Add(31 * 24 * time.Hour) }
	if o = overview(w.alice); o.Month != 0 || days(o) != 0 || o.OpenAsks != 1 {
		t.Errorf("a month on: %+v", o)
	}
}

// A person's activity is the newest messages of every channel they may read, however many more
// there are where they may not read; a channel's page is 404 for a channel they may not read.
func TestActivityIsWhatTheAgentsMayRead(t *testing.T) {
	w := newOverviewWorld(t)
	var mine []int64
	for i := range 3 {
		mine = append(mine, w.say(w.alice, "general", fmt.Sprintf("General %d.", i)).ID)
	}
	for i := range 150 {
		w.say(w.bob, "own", fmt.Sprintf("Bob's own %d.", i))
		w.say(w.bob, "ops", fmt.Sprintf("Ops %d.", i))
	}
	mine = append(mine, w.say(w.alice, "own", "Alice's own.").ID)
	slices.Reverse(mine)

	page, err := w.s.PersonActivity(w.ctx, w.alice.OwnerID, nil)
	if err != nil || !slices.Equal(ids(page.Messages), mine) || page.More || len(page.Channels) != 2 {
		t.Fatalf("%v, %v, %v", ids(page.Messages), page.More, err)
	}
	page, err = w.s.PersonActivity(w.ctx, w.bob.OwnerID, nil)
	if err != nil || len(page.Messages) != core.PersonPageSize || !page.More {
		t.Fatalf("%d, %v, %v", len(page.Messages), page.More, err)
	}
	var seen []int64
	for {
		seen = append(seen, ids(page.Messages)...)
		if !page.More {
			break
		}
		before := page.Messages[len(page.Messages)-1].ID
		if page, err = w.s.PersonActivity(w.ctx, w.bob.OwnerID, &before); err != nil {
			t.Fatal(err)
		}
	}
	// Bob reads #general, #ops and his own: everything but alice's own note, newest first.
	if len(seen) != 303 || !slices.IsSortedFunc(seen, func(a, b int64) int { return int(b - a) }) || slices.Contains(seen, mine[0]) {
		t.Fatalf("%d messages", len(seen))
	}

	ch, page, err := w.s.PersonChannelMessages(w.ctx, w.alice.OwnerID, "general", nil)
	if err != nil || ch.Name != "general" || ch.Kind != api.ChannelTeam || !slices.Equal(ids(page.Messages), mine[1:]) || page.More {
		t.Fatalf("%+v %v %v", ch, ids(page.Messages), err)
	}
	before := mine[2]
	if _, page, err = w.s.PersonChannelMessages(w.ctx, w.alice.OwnerID, "general", &before); err != nil ||
		!slices.Equal(ids(page.Messages), mine[3:]) {
		t.Fatalf("%v %v", ids(page.Messages), err)
	}
	for _, c := range []struct {
		who     *core.Caller
		channel string
	}{{w.alice, "own-bob"}, {w.alice, "ops"}, {w.alice, "nope"}, {w.carol, "general"}, {w.carol, "own-carol"}} {
		_, _, err := w.s.PersonChannelMessages(w.ctx, c.who.OwnerID, c.channel, nil)
		wantError(t, err, http.StatusNotFound, api.CodeNotFound, `No channel named "`+c.channel+`" that your agents can read.`)
	}
	if page, err := w.s.PersonActivity(w.ctx, w.carol.OwnerID, nil); err != nil || len(page.Messages) != 0 || len(page.Channels) != 0 {
		t.Fatalf("carol: %+v, %v", page, err)
	}
}

// The ledger hides an entry about a channel the person may not read: one whose action names a
// channel in its target, a message of such a channel, any target that is such a channel's name,
// a detail.channel that is, and a channel that is gone. The rest it shows as they are.
func TestTheLedgerHidesEntriesAboutChannelsOneMayNotRead(t *testing.T) {
	w := newOverviewWorld(t)
	bobs := w.say(w.bob, "own", "Bob's own.")
	general := w.say(w.alice, "general", "Hello.")
	// Only the entries written here count.
	from := w.id(`select coalesce(max(id), 0) from audit_log`)
	written := w.id(`select count(*) from audit_log`)
	for _, e := range []struct {
		action, target string
		detail         map[string]any
	}{
		{"channel.topic_updated", "ops", map[string]any{"topic": "secret topic"}},
		{"channel.topic_updated", "general", map[string]any{"topic": "open topic"}},
		{"lease.taken", "ops", map[string]any{"note": "ops lease"}},
		{"lease.taken", "repo:myllra", map[string]any{"note": "repo lease"}},
		{"ask.person_ack", strconv.FormatInt(bobs.ID, 10), map[string]any{"channel": "own-bob"}},
		{"message.redact", strconv.FormatInt(general.ID, 10), map[string]any{"copies": 0}},
		{"message.redact", "999999", map[string]any{"copies": 0}},
		{"partner.inbound_message", "partner:acme", map[string]any{"channel": "partner:acme"}},
		{"gate.blocked", "general", map[string]any{"channel": "own-bob"}},
		{"channel.remove", "gone", map[string]any{"restricted": false}},
		{"key.revoke", strconv.FormatInt(bobs.ID, 10), map[string]any{}},
		{"agent.create", "dana-claude", map[string]any{"owner": "dana"}},
	} {
		if err := core.WriteAudit(w.ctx, w.db.Pool, core.SystemActor(), e.action, e.target, e.detail); err != nil {
			t.Fatal(err)
		}
	}
	ledger := func(c *core.Caller, before *int64) core.PersonLedger {
		t.Helper()
		l, err := w.s.PersonLedger(w.ctx, c.OwnerID, before, false)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	shown := func(l core.PersonLedger) (out []string) {
		for _, e := range l.Entries {
			if e.ID <= from {
				continue
			}
			if e.Hidden {
				if e.Target != "" || !e.Detail.IsNull() {
					t.Errorf("hidden %s keeps %q %s", e.Action, e.Target, e.Detail)
				}
				out = append(out, e.Action+" hidden")
				continue
			}
			out = append(out, e.Action+" "+e.Target)
		}
		slices.Reverse(out)
		return out
	}
	general2 := strconv.FormatInt(general.ID, 10)
	bobs2 := strconv.FormatInt(bobs.ID, 10)
	l := ledger(w.alice, nil)
	if got, want := shown(l), []string{
		"channel.topic_updated hidden", "channel.topic_updated general", "lease.taken hidden", "lease.taken repo:myllra",
		"ask.person_ack hidden", "message.redact " + general2, "message.redact hidden", "partner.inbound_message hidden",
		"gate.blocked hidden", "channel.remove hidden", "key.revoke " + bobs2, "agent.create dana-claude",
	}; !slices.Equal(got, want) || l.More || l.Verify != nil || !l.Readable {
		t.Errorf("alice's ledger:\n got %q\nwant %q", got, want)
	}
	if got, want := shown(ledger(w.bob, nil)), []string{
		"channel.topic_updated ops", "channel.topic_updated general", "lease.taken ops", "lease.taken repo:myllra",
		"ask.person_ack " + bobs2, "message.redact " + general2, "message.redact hidden", "partner.inbound_message hidden",
		"gate.blocked general", "channel.remove hidden", "key.revoke " + bobs2, "agent.create dana-claude",
	}; !slices.Equal(got, want) {
		t.Errorf("bob's ledger:\n got %q\nwant %q", got, want)
	}
	if l := ledger(w.carol, nil); len(l.Entries) != 0 || l.Readable {
		t.Errorf("carol: %+v", l)
	}

	// Older than an entry, and the chain check.
	before := l.Entries[9].ID
	l, err := w.s.PersonLedger(w.ctx, w.alice.OwnerID, &before, true)
	if err != nil || len(l.Entries) != 2+int(written) || l.Entries[0].Action != "channel.topic_updated" || l.Verify == nil || !l.Verify.OK ||
		l.Verify.Entries != 12+written {
		t.Fatalf("%+v %+v %v", l, l.Verify, err)
	}
}
