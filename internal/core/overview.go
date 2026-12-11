package core

// A person's view of the team's traffic, for the portal's read-only pages (SPEC.md, "The
// portal's overview"): the channels a live agent of theirs may read (personSeesChannelSQL, the
// rule /portal/files uses), the messages in them, and numbers over them. A person without a live
// agent, and a partner organisation's person, sees no channel and so nothing at all.
//
// Nothing here writes. Reading moves no cursor, claim, lease, session or last_seen_at, so no
// agent looks busier, and no message looks read, for a person having looked.
//
// Visibility is worked out once per channel, never per message: the channels come first (a
// small set), then the messages are found by channel id through messages_channel.

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// PersonPageSize is how many messages, or audit entries, one page of the portal shows.
const PersonPageSize = 100

// PersonChannel is a channel a person may read through a live agent.
type PersonChannel struct {
	ID         int64
	Name       string
	Kind       api.ChannelKind
	Topic      string
	Restricted bool
	// PartnerOrg is the partner organisation of a partner channel; nil otherwise.
	PartnerOrg *string
	// LastMessageAt is when its newest message was posted; nil while it holds none.
	LastMessageAt *time.Time
	// Week is how many messages it got in the last 7 days, and OpenAsks how many of its asks are
	// open now (what GET /api/v1/open?channel= lists). PersonChannels fills them in.
	Week, OpenAsks int64
	// Days is how many messages it got on each of the last SparkDays days, in UTC, oldest first;
	// the last is today, so far. PersonChannels fills it in.
	Days []int64
}

// personChannelsSQL is the channels person $1 may read, with their newest message's time;
// callers add an and and the order.
var personChannelsSQL = `select ch.id, ch.name, ch.kind, ch.topic, ch.restricted, po.slug,
                last.created_at
           from channels ch
           left join partner_orgs po on po.id = ch.partner_org_id
           left join lateral (select m.created_at from messages m
                               where m.channel_id = ch.id
                               order by m.id desc limit 1) last on true
          where ` + strings.ReplaceAll(personSeesChannelSQL, "$2", "$1")

func scanPersonChannel(row pgx.CollectableRow) (PersonChannel, error) {
	var ch PersonChannel
	var kind string
	if err := row.Scan(&ch.ID, &ch.Name, &kind, &ch.Topic, &ch.Restricted, &ch.PartnerOrg, &ch.LastMessageAt); err != nil {
		return PersonChannel{}, err
	}
	ch.Kind = KindOf(kind)
	ch.LastMessageAt = timeInUTC(ch.LastMessageAt)
	return ch, nil
}

// personChannels is the channels person may read through a live agent, by name.
func personChannels(ctx context.Context, q db.Querier, person int64) ([]PersonChannel, error) {
	channels, err := selectAll(ctx, q, scanPersonChannel, personChannelsSQL+" order by ch.name", person)
	if err != nil {
		return nil, fmt.Errorf("list the channels a person may read: %w", err)
	}
	return channels, nil
}

func channelIDs(channels []PersonChannel) []int64 {
	ids := make([]int64, len(channels))
	for i, ch := range channels {
		ids[i] = ch.ID
	}
	return ids
}

// openAsksByChannelSQL counts the open asks of each of the channels $1: an ask, not redacted,
// that no claim's done and no person's ack closed (openInChannelIDsSQL), through messages_asks.
const openAsksByChannelSQL = `select m.channel_id, count(*) from messages m
          where m.channel_id = any($1) and m.ask and m.redacted_at is null
            and not ` + ClosedSQL + `
          group by m.channel_id`

// channelDaysSQL counts the messages of each of the channels $1 from id $3 on: in buckets, each
// from one of the ids $2 (ascending) to the next (bucket 0 is what comes before the first), and
// from ids $4 and $5 on. It reads the index messages_channel alone.
const channelDaysSQL = `select m.channel_id, width_bucket(m.id, $2::bigint[]), count(*),
                count(*) filter (where m.id >= $4), count(*) filter (where m.id >= $5)
           from messages m
          where m.channel_id = any($1) and m.id >= $3
          group by 1, 2`

// SparkDays is how many days a channel's row counts one by one.
const SparkDays = 14

// dayStarts is the start of each of the last n days in UTC, oldest first; the last is today's.
func dayStarts(now time.Time, n int) []time.Time {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	days := make([]time.Time, n)
	for i := range days {
		days[i] = today.AddDate(0, 0, i-(n-1))
	}
	return days
}

// channelCount is what channelDays counts of one channel.
type channelCount struct {
	// Days are its messages on each day, oldest first; All every message from the scan's first
	// id on, the days and what comes before them.
	Days []int64
	All  int64
	// Week and Day are its messages from the ids weekFrom and dayFrom on.
	Week, Day int64
}

// channelDays counts the messages of each of the channels ids from the id from on: on each day,
// from each of the ids dayFrom (the first of a day each, ascending) to the next, the last up to
// now; in all; and from the ids weekFrom and dayFrom on. Every channel gets a count.
func channelDays(ctx context.Context, q db.Querier, ids []int64, from, weekFrom, dayFrom int64, days []int64) (map[int64]*channelCount, error) {
	counts := make(map[int64]*channelCount, len(ids))
	for _, id := range ids {
		counts[id] = &channelCount{Days: make([]int64, len(days))}
	}
	rows, err := q.Query(ctx, channelDaysSQL, ids, days, from, weekFrom, dayFrom)
	if err != nil {
		return nil, fmt.Errorf("count a person's channels' messages: %w", err)
	}
	var id, bucket, n, week, day int64
	_, err = pgx.ForEachRow(rows, []any{&id, &bucket, &n, &week, &day}, func() error {
		c, ok := counts[id]
		if !ok {
			return nil
		}
		c.All, c.Week, c.Day = c.All+n, c.Week+week, c.Day+day
		if bucket >= 1 && bucket <= int64(len(c.Days)) {
			c.Days[bucket-1] = n
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("count a person's channels' messages: %w", err)
	}
	return counts, nil
}

// channelNumbers fills in each of channels' messages in the last 7 days and on each of the last
// SparkDays days, from counts, and its open asks.
func channelNumbers(ctx context.Context, q db.Querier, channels []PersonChannel, counts map[int64]*channelCount) error {
	open, err := countsByChannel(ctx, q, openAsksByChannelSQL, channelIDs(channels))
	if err != nil {
		return fmt.Errorf("count a person's channels' open asks: %w", err)
	}
	for i := range channels {
		ch := &channels[i]
		c := counts[ch.ID]
		ch.Week, ch.OpenAsks = c.Week, open[ch.ID]
		ch.Days = slices.Clone(c.Days[max(0, len(c.Days)-SparkDays):])
	}
	return nil
}

// PersonChannels are the channels person may read through a live agent, by name, each with how
// many messages it got in the last 7 days and on each of the last SparkDays days, and how many of
// its asks are open. None for a person without a live agent or of a partner organisation.
func (s *Service) PersonChannels(ctx context.Context, person int64) ([]PersonChannel, error) {
	q := s.DB.Pool
	channels, err := personChannels(ctx, q, person)
	if err != nil || len(channels) == 0 {
		return channels, err
	}
	// The last 7 days, then the start of each day; the days reach further back than the week.
	now := s.Now().UTC()
	from, err := firstIDsFrom(ctx, q, append([]time.Time{now.Add(-7 * 24 * time.Hour)}, dayStarts(now, SparkDays)...)...)
	if err != nil {
		return nil, err
	}
	weekFrom, daysFrom := from[0], from[1:]
	// The list shows no 24 hours, so the week stands in for them.
	counts, err := channelDays(ctx, q, channelIDs(channels), daysFrom[0], weekFrom, weekFrom, daysFrom)
	if err != nil {
		return nil, err
	}
	if err := channelNumbers(ctx, q, channels, counts); err != nil {
		return nil, err
	}
	return channels, nil
}

func countsByChannel(ctx context.Context, q db.Querier, sql string, args ...any) (map[int64]int64, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	counts := map[int64]int64{}
	var id, n int64
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		counts[id] = n
		return nil
	})
	return counts, err
}

// firstIDsFromSQL is, for each time in $1, the first message id at or after it: every message
// below it is older, every one from it on is not. A message's id and created_at rise together
// (both are handed out under the writers' lock, messages_in_order), so a binary search over the
// primary key finds it in some 40 index probes, however many messages there are, where a scan
// of messages.created_at would read every message in the window; there is no index on
// created_at. Past the newest message it is one past the newest id.
const firstIDsFromSQL = `select (with recursive b(lo, hi) as (
             select coalesce(min(id), 0), coalesce(max(id), 0) + 1 from messages
           union all
             select case when p.id < b.hi and p.created_at < t.at then p.id + 1 else b.lo end,
                    case when p.id < b.hi and p.created_at < t.at then b.hi else (b.lo + b.hi) / 2 end
               from b
               left join lateral (select m.id, m.created_at from messages m
                                   where m.id >= (b.lo + b.hi) / 2
                                   order by m.id limit 1) p on true
              where b.lo < b.hi)
           select max(lo) from b)
      from unnest($1::timestamptz[]) with ordinality as t(at, n)
     order by t.n`

// firstIDsFrom is firstIDsFromSQL for each of times, in their order.
func firstIDsFrom(ctx context.Context, q db.Querier, times ...time.Time) ([]int64, error) {
	ids, err := selectAll(ctx, q, pgx.RowTo[int64], firstIDsFromSQL, times)
	if err != nil {
		return nil, fmt.Errorf("find where a time window starts: %w", err)
	}
	return ids, nil
}

// PersonMessages is one page of messages a person may read, newest first.
type PersonMessages struct {
	// Channels are the channels the person may read, by name.
	Channels []PersonChannel
	Messages []api.Message
	// More: older messages are there, below the last of Messages.
	More bool
}

// pageOf cuts messages, newest first and one more than a page when there are more, to a page.
func pageOf(channels []PersonChannel, messages []api.Message) PersonMessages {
	page := PersonMessages{Channels: channels, Messages: messages}
	if len(messages) > PersonPageSize {
		page.Messages, page.More = messages[:PersonPageSize], true
	}
	return page
}

// PersonChannelMessages is the channel named channel, when person may read it through a live
// agent (404 as for one that does not exist otherwise), and a page of its messages, newest first,
// below before when it is given. The messages are read and rendered as GET
// /api/v1/channels/{channel}/messages reads them.
func (s *Service) PersonChannelMessages(ctx context.Context, person int64, channel string, before *int64) (PersonChannel, PersonMessages, error) {
	if err := rules.NoNul(channel, "The channel name"); err != nil {
		return PersonChannel{}, PersonMessages{}, err
	}
	q := s.DB.Pool
	channels, err := personChannels(ctx, q, person)
	if err != nil {
		return PersonChannel{}, PersonMessages{}, err
	}
	i := slices.IndexFunc(channels, func(ch PersonChannel) bool { return ch.Name == channel })
	if i < 0 {
		return PersonChannel{}, PersonMessages{}, apierr.NotFound(fmt.Sprintf(
			"No channel named \"%s\" that your agents can read.", channel))
	}
	ch := channels[i]
	sql, args := readScope{channelID: ch.ID, before: before}.readSQL(nil, PersonPageSize+1)
	messages, err := QueryMessages(ctx, q, sql, args...)
	if err != nil {
		return PersonChannel{}, PersonMessages{}, err
	}
	return ch, pageOf(channels, messages), nil
}

// activityIDsSQL is the ids of the newest $3 messages below $2 in any of the channels $1. Each
// channel gives its newest $3 from messages_channel alone and the newest of those are kept, so
// the read takes as long however the traffic is spread over the channels.
const activityIDsSQL = `select x.id from unnest($1::bigint[]) as c(id)
          cross join lateral (select m.id from messages m
                               where m.channel_id = c.id and m.id < $2
                               order by m.id desc limit $3) x
          order by x.id desc limit $3`

// PersonActivity is a page of the messages of every channel person may read through a live
// agent, merged, newest first, below before when it is given.
func (s *Service) PersonActivity(ctx context.Context, person int64, before *int64) (PersonMessages, error) {
	q := s.DB.Pool
	channels, err := personChannels(ctx, q, person)
	if err != nil || len(channels) == 0 {
		return PersonMessages{Channels: channels}, err
	}
	below := int64(math.MaxInt64)
	if before != nil {
		below = *before
	}
	ids, err := selectAll(ctx, q, pgx.RowTo[int64], activityIDsSQL, channelIDs(channels), below, PersonPageSize+1)
	if err != nil {
		return PersonMessages{}, fmt.Errorf("find a person's newest messages: %w", err)
	}
	messages, err := MessagesByIDs(ctx, q, ids)
	if err != nil {
		return PersonMessages{}, err
	}
	slices.Reverse(messages)
	return pageOf(channels, messages), nil
}

// PersonOverview is what the portal's overview counts over the channels a person may read.
type PersonOverview struct {
	// Channels are those channels, by name, as PersonChannels gives them.
	Channels []PersonChannel
	// Day, Week and Month count their messages in the last 24 hours, 7 days and 30 days.
	Day, Week, Month int64
	// Days counts their messages, asks and authors on each of the last OverviewDays days, in
	// UTC, oldest first; the last is today, so far.
	Days []DayCount
	// Hours counts their messages on the last HeatmapDays of those days by weekday, Monday
	// first, and hour of the day, in UTC.
	Hours [7][24]int64
	// Authors are who wrote the most of them in the last 7 days, most first.
	Authors []AuthorCount
	// OpenAsks are their asks open now; AsksOpened those asked, and AsksDone those closed (by
	// a done or a person's ack), in the last 7 days.
	OpenAsks, AsksOpened, AsksDone int64
	// Seen are the live agents of the host organisation seen in the last 24 hours, the most
	// recent first, as who shows them to every agent.
	Seen []SeenAgent
	// Statuses are what the sessions of the host organisation's live agents say they are doing,
	// the newest first, as who shows them to every agent (SPEC.md, "Status").
	Statuses []AgentStatus
	// Leases are the live leases, oldest first, as GET /api/v1/leases lists them to every agent
	// of the host organisation.
	Leases []api.Lease
	// Now is the time the overview was read at, which how long a status has stood counts to.
	Now time.Time
}

// DayCount is what a day held.
type DayCount struct {
	Day time.Time
	// Count is how many messages were posted that day, Asks how many of them were asks, and
	// Authors how many agents and hooks wrote them.
	Count, Asks, Authors int64
	// Done is how many asks were closed that day, by a done or a person's ack, whenever they
	// were asked.
	Done int64
}

// AuthorCount is how many messages one author wrote.
type AuthorCount struct {
	// Kind is agent or hook. Name is the agent's handle or the hook's name, and Owner its person.
	Kind  api.AuthorKind
	Name  string
	Owner string
	// PartnerOrg is set for an agent of a partner organisation.
	PartnerOrg *string
	Count      int64
}

// SeenAgent is an agent and when it last called in.
type SeenAgent struct {
	Handle, Owner string
	LastSeenAt    time.Time
}

// OverviewAuthors is how many authors the overview lists.
const OverviewAuthors = 10

// OverviewDays is how many days the overview counts one by one.
const OverviewDays = 30

// HeatmapDays is how many of those days the overview also counts by weekday and hour: four
// weeks, so each weekday comes round four times, today's the last time so far.
const HeatmapDays = 28

const (
	// activitySQL counts the messages and asks of the channels $1 from id $2 on by the hour they
	// were posted in and their author: an agent by its id, a hook by minus its id, so the two never
	// meet. The hours are whole hours in UTC (date_bin counts from a Monday's midnight, the same in
	// every time zone). It reads the messages themselves, for the time and the author.
	activitySQL = `select date_bin('1 hour', m.created_at, timestamptz '2000-01-03 00:00:00+00'),
                coalesce(m.agent_id, -m.hook_id), count(*), count(*) filter (where m.ask)
           from messages m
          where m.channel_id = any($1) and m.id >= $2
          group by 1, 2`
	// doneDaysSQL counts the asks of the channels $1 closed from $3 on in buckets, each from one
	// of the times $2 (ascending) to the next. An ask is closed when its claim is done or a person
	// acks it, whichever came first; claims and person_acks hold only asks, so are small.
	doneDaysSQL = `select width_bucket(x.at, $2::timestamptz[]), count(*)
           from (select k.message_id, least(d.done_at, pk.acked_at) as at
                   from (select d.message_id from claims d where d.done_at >= $3
                         union
                         select pk.message_id from person_acks pk where pk.acked_at >= $3) k
                   left join claims d on d.message_id = k.message_id
                   left join person_acks pk on pk.message_id = k.message_id) x
           join messages m on m.id = x.message_id
          where m.channel_id = any($1) and x.at >= $3
          group by 1`
	// authorsSQL is who wrote the most messages of the channels $1 from id $2 on.
	authorsSQL = `select case when x.agent_id is not null then 'agent' else 'hook' end,
                coalesce(a.handle, h.name, ''), coalesce(ap.handle, hp.handle, ''), apo.slug, x.n
           from (select m.agent_id, m.hook_id, count(*) as n from messages m
                  where m.channel_id = any($1) and m.id >= $2
                  group by m.agent_id, m.hook_id
                  order by n desc, m.agent_id, m.hook_id
                  limit $3) x
           left join agents a on a.id = x.agent_id
           left join persons ap on ap.id = a.owner_id
           left join partner_orgs apo on apo.id = ap.partner_org_id
           left join hooks h on h.id = x.hook_id
           left join agents ha on ha.id = h.created_by
           left join persons hp on hp.id = ha.owner_id
          order by x.n desc, 2, 3`
	// asksSQL counts the asks of the channels $1: open now, asked from id $2 on, and closed since
	// $3 (by a done claim or a person's ack).
	asksSQL = `select (select count(*) from messages m
                  where m.channel_id = any($1) and m.ask and m.redacted_at is null
                    and not ` + ClosedSQL + `),
                (select count(*) from messages m where m.channel_id = any($1) and m.ask and m.id >= $2),
                (select count(*) from messages m
                  where m.channel_id = any($1)
                    and m.id in (select d.message_id from claims d where d.done_at >= $3
                                 union
                                 select pk.message_id from person_acks pk where pk.acked_at >= $3))`
	// seenAgentsSQL is the live agents of the host organisation seen since $1.
	seenAgentsSQL = `select a.handle, p.handle, a.last_seen_at
           from agents a join persons p on p.id = a.owner_id
          where a.removed_at is null and (a.expires_at is null or a.expires_at > now())
            and p.removed_at is null and p.partner_org_id is null
            and a.last_seen_at >= $1
          order by a.last_seen_at desc, a.handle`
)

// PersonOverview counts the messages and asks of the channels person may read through a live
// agent, over the last 24 hours, 7 days, 30 days, day by day and by weekday and hour, with who
// wrote the most, who was seen, what the sessions say they are doing and the live leases. All
// zero, and no one seen, for a person without a live agent or of a partner organisation.
//
// Every count of messages reads only the ids of its window, found by firstIDsFrom. The counts by
// channel and by day come from the index messages_channel alone; the asks and authors by day and
// the weekday and hour counts take one pass over the messages of the days.
func (s *Service) PersonOverview(ctx context.Context, person int64) (PersonOverview, error) {
	q := s.DB.Pool
	now := s.Now().UTC()
	channels, err := personChannels(ctx, q, person)
	if err != nil || len(channels) == 0 {
		return PersonOverview{Channels: channels}, err
	}
	out := PersonOverview{Channels: channels}
	ids := channelIDs(channels)

	// The windows: 24 hours, 7 days and 30 days, then the start of each of the days. The 30 days
	// start before the first of the days, at this time of day.
	days := dayStarts(now, OverviewDays)
	times := append([]time.Time{now.Add(-24 * time.Hour), now.Add(-7 * 24 * time.Hour), now.Add(-30 * 24 * time.Hour)}, days...)
	from, err := firstIDsFrom(ctx, q, times...)
	if err != nil {
		return PersonOverview{}, err
	}
	dayFrom, weekFrom, monthFrom, daysFrom := from[0], from[1], from[2], from[3:]

	counts, err := channelDays(ctx, q, ids, monthFrom, weekFrom, dayFrom, daysFrom)
	if err != nil {
		return PersonOverview{}, err
	}
	if err := channelNumbers(ctx, q, out.Channels, counts); err != nil {
		return PersonOverview{}, err
	}
	out.Days = make([]DayCount, OverviewDays)
	for i, day := range days {
		out.Days[i].Day = day
	}
	for _, c := range counts {
		out.Day, out.Week, out.Month = out.Day+c.Day, out.Week+c.Week, out.Month+c.All
		for i, n := range c.Days {
			out.Days[i].Count += n
		}
	}
	if out.Hours, err = activity(ctx, q, out.Days, ids, daysFrom[0]); err != nil {
		return PersonOverview{}, err
	}
	if err := asksDone(ctx, q, out.Days, ids); err != nil {
		return PersonOverview{}, err
	}
	out.Authors, err = selectAll(ctx, q, func(row pgx.CollectableRow) (AuthorCount, error) {
		var a AuthorCount
		var kind string
		err := row.Scan(&kind, &a.Name, &a.Owner, &a.PartnerOrg, &a.Count)
		a.Kind = api.AuthorAgent
		if kind == "hook" {
			a.Kind = api.AuthorHook
		}
		return a, err
	}, authorsSQL, ids, weekFrom, OverviewAuthors)
	if err != nil {
		return PersonOverview{}, fmt.Errorf("count a person's authors: %w", err)
	}
	if err := q.QueryRow(ctx, asksSQL, ids, weekFrom, times[1]).Scan(&out.OpenAsks, &out.AsksOpened, &out.AsksDone); err != nil {
		return PersonOverview{}, fmt.Errorf("count a person's asks: %w", err)
	}
	out.Seen, err = selectAll(ctx, q, func(row pgx.CollectableRow) (SeenAgent, error) {
		var a SeenAgent
		err := row.Scan(&a.Handle, &a.Owner, &a.LastSeenAt)
		a.LastSeenAt = a.LastSeenAt.UTC()
		return a, err
	}, seenAgentsSQL, times[0])
	if err != nil {
		return PersonOverview{}, fmt.Errorf("list the agents seen lately: %w", err)
	}
	if out.Statuses, err = LiveStatuses(ctx, q, nil, true); err != nil {
		return PersonOverview{}, err
	}
	leases, err := queryLeases(ctx, q, listLeasesSQL, nil)
	if err != nil {
		return PersonOverview{}, err
	}
	out.Leases, out.Now = leasesOf(leases), now
	return out, nil
}

// activity fills in the asks and the authors of each of days, the days in UTC that start with
// the first and end now, from the message id from on, in the channels ids; and counts the
// messages of the last HeatmapDays of them by weekday and hour.
func activity(ctx context.Context, q db.Querier, days []DayCount, ids []int64, from int64) ([7][24]int64, error) {
	var grid [7][24]int64
	rows, err := q.Query(ctx, activitySQL, ids, from)
	if err != nil {
		return grid, fmt.Errorf("count a person's messages by hour and author: %w", err)
	}
	authors := make([]map[int64]bool, len(days))
	var hour time.Time
	var author, n, asks int64
	_, err = pgx.ForEachRow(rows, []any{&hour, &author, &n, &asks}, func() error {
		hour = hour.UTC()
		i := int(hour.Sub(days[0].Day) / (24 * time.Hour))
		if hour.Before(days[0].Day) || i >= len(days) {
			return nil
		}
		days[i].Asks += asks
		if authors[i] == nil {
			authors[i] = map[int64]bool{}
		}
		authors[i][author] = true
		if i >= len(days)-HeatmapDays {
			grid[(hour.Weekday()+6)%7][hour.Hour()] += n
		}
		return nil
	})
	if err != nil {
		return grid, fmt.Errorf("count a person's messages by hour and author: %w", err)
	}
	for i := range days {
		days[i].Authors = int64(len(authors[i]))
	}
	return grid, nil
}

// asksDone fills in how many asks of the channels ids were closed on each of days.
func asksDone(ctx context.Context, q db.Querier, days []DayCount, ids []int64) error {
	starts := make([]time.Time, len(days))
	for i, d := range days {
		starts[i] = d.Day
	}
	done, err := countsByChannel(ctx, q, doneDaysSQL, ids, starts, starts[0])
	if err != nil {
		return fmt.Errorf("count a person's asks done by day: %w", err)
	}
	for bucket, n := range done {
		if bucket >= 1 && bucket <= int64(len(days)) {
			days[bucket-1].Done = n
		}
	}
	return nil
}
