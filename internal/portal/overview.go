package portal

// The read-only pages over the team's traffic (SPEC.md, "The portal's overview"): numbers, the
// channels, one channel's messages, every message merged, and the audit log. A person sees what
// their live agents may read, and no more; core decides that (core.PersonChannels and the
// functions beside it). The pages hold no form, and reading them changes nothing.

import (
	"cmp"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/oauthbroker"
)

const second = "2006-01-02 15:04:05 UTC"

// pageHead is the top of a page: its title, the line under it, and the page the navigation
// marks.
type pageHead struct {
	Nav, Title, Lead string
}

// signedIn is the request's session; without one it writes the sign-in page, as GET /portal
// does, and gives nil.
func (p *Portal) signedIn(w http.ResponseWriter, r *http.Request) (*oauthbroker.Session, error) {
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil || s != nil {
		return s, err
	}
	return nil, p.writeLogin(w)
}

// beforeOf is the page's before parameter: nil when it is missing, else an id above 0.
func beforeOf(r *http.Request, what string) (*int64, error) {
	raw := r.URL.Query().Get("before")
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return nil, apierr.Invalid(fmt.Sprintf("before is %s, a whole number above 0.", what))
	}
	return &n, nil
}

// nothingToShow is what a page says to a person whose agents may read no channel.
const nothingToShow = "No live agent of yours can read a channel, so there is nothing to show here."

func when(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(minuteUTC)
}

func channelHref(name string) string { return "/portal/channels/" + url.PathEscape(name) }

// messageHref is the page of channel that starts at message id, at the message.
func messageHref(channel string, id int64) string {
	return channelHref(channel) + "?before=" + strconv.FormatInt(id+1, 10) + "#m" + strconv.FormatInt(id, 10)
}

// kindText says what kind of channel it is.
func kindText(ch core.PersonChannel) string {
	text := string(ch.Kind)
	if ch.Kind == api.ChannelPartner && ch.PartnerOrg != nil {
		text += " (" + *ch.PartnerOrg + ")"
	}
	if ch.Restricted {
		text += ", restricted"
	}
	return text
}

// channelRow is a channel in a table.
type channelRow struct {
	Name, Href, Kind, Topic, Last string
	Week, OpenAsks                int64
	// Spark is its messages a day, the days of sparkDays, drawn small (charts.go).
	Spark string
}

// channelRows are channels in a table; sparkDays are the days their Days count.
func channelRows(channels []core.PersonChannel, sparkDays []time.Time) []channelRow {
	rows := make([]channelRow, len(channels))
	for i, ch := range channels {
		rows[i] = channelRow{Name: ch.Name, Href: channelHref(ch.Name), Kind: kindText(ch), Topic: ch.Topic,
			Last: when(ch.LastMessageAt), Week: ch.Week, OpenAsks: ch.OpenAsks, Spark: sparkline(ch.Name, sparkDays, ch.Days)}
	}
	return rows
}

// ---- GET /portal/overview ----

type overviewView struct {
	Head                           pageHead
	Empty                          bool
	Day, Week, Month               int64
	Charts                         overviewCharts
	OpenAsks, AsksOpened, AsksDone int64
	Channels                       []channelRow
	Authors                        []authorRow
	// Doing is what the sessions of the team's live agents say they are doing, the newest
	// first; Seen the other agents seen in the last 24 hours.
	Doing []doingRow
	Seen  []seenRow
}

// overviewCharts are the overview's charts, as markup made in charts.go, what their legends say,
// and the same numbers in tables.
type overviewCharts struct {
	// From is the first of the days.
	From                    string
	Messages, Asks, Authors string
	AskKeys                 []legendKey
	Days                    []dayRow
	Hours                   string
	HourKeys                []legendKey
	HourNames               []string
	HourRows                []hourRow
}

type dayRow struct {
	Day                        string
	Count, Asks, Done, Authors int64
}

type hourRow struct {
	Day    string
	Counts [24]int64
}

type authorRow struct {
	Author string
	Count  int64
	// Share is its count's part of the most, from 0 to 1, for its bar.
	Share string
}

type seenRow struct {
	Handle, Owner, LastSeen string
	Leases                  []leaseRow
}

// doingRow is one session's status: agent (owner) · session · text · for how long, and the
// leases of its agent, under the agent's newest status only.
type doingRow struct {
	Agent, Owner, Session, Text, For string
	Leases                           []leaseRow
}

// leaseRow is a live lease: what it is on and why.
type leaseRow struct {
	Resource, Note string
}

// Overview is GET /portal/overview: numbers over the channels the person may read.
func (p *Portal) Overview(w http.ResponseWriter, r *http.Request) error {
	s, err := p.signedIn(w, r)
	if s == nil || err != nil {
		return err
	}
	o, err := p.svc.PersonOverview(r.Context(), s.PersonID)
	if err != nil {
		return err
	}
	return writePage(w, "overview.html", overviewOf(s, o))
}

func overviewOf(s *oauthbroker.Session, o core.PersonOverview) overviewView {
	v := overviewView{
		Head: pageHead{Nav: "overview", Title: "Overview",
			Lead: fmt.Sprintf("The traffic in the %d channels your agents can read, @%s.", len(o.Channels), s.PersonHandle)},
		Empty: len(o.Channels) == 0, Day: o.Day, Week: o.Week, Month: o.Month,
		OpenAsks: o.OpenAsks, AsksOpened: o.AsksOpened, AsksDone: o.AsksDone,
	}
	if v.Empty {
		v.Head.Lead = nothingToShow
	}
	v.Charts = chartsOf(o)
	days := make([]time.Time, len(o.Days))
	for i, d := range o.Days {
		days[i] = d.Day
	}
	// The busiest channels first.
	channels := channelRows(o.Channels, days[max(0, len(days)-core.SparkDays):])
	slices.SortStableFunc(channels, func(a, b channelRow) int { return cmp.Compare(b.Week, a.Week) })
	v.Channels = channels
	var most int64
	for _, a := range o.Authors {
		most = max(most, a.Count)
	}
	for _, a := range o.Authors {
		v.Authors = append(v.Authors, authorRow{Author: authorText(a.Kind, a.Name, a.Owner, a.PartnerOrg), Count: a.Count,
			Share: share(a.Count, most)})
	}
	leases := map[string][]leaseRow{}
	for _, l := range o.Leases {
		leases[l.Agent] = append(leases[l.Agent], leaseRow{Resource: l.Resource, Note: l.Note})
	}
	doing := map[string]bool{}
	for _, st := range o.Statuses {
		row := doingRow{Agent: st.Agent, Owner: st.Owner, Session: st.Session, Text: st.Text, For: standing(o.Now.Sub(st.Since))}
		if !doing[st.Agent] {
			row.Leases = leases[st.Agent]
		}
		doing[st.Agent] = true
		v.Doing = append(v.Doing, row)
	}
	for _, a := range o.Seen {
		if !doing[a.Handle] {
			v.Seen = append(v.Seen, seenRow{Handle: a.Handle, Owner: a.Owner, LastSeen: a.LastSeenAt.Format(minuteUTC),
				Leases: leases[a.Handle]})
		}
	}
	return v
}

// standing says how long a status has stood, as "under a minute", "40 min", "1 h 20 min" or
// "2 d 3 h".
func standing(d time.Duration) string {
	minutes := int64(d / time.Minute)
	switch {
	case minutes < 1:
		return "under a minute"
	case minutes < 60:
		return fmt.Sprintf("%d min", minutes)
	case minutes < 24*60:
		if minutes%60 == 0 {
			return fmt.Sprintf("%d h", minutes/60)
		}
		return fmt.Sprintf("%d h %d min", minutes/60, minutes%60)
	}
	if hours := minutes / 60 % 24; hours != 0 {
		return fmt.Sprintf("%d d %d h", minutes/(24*60), hours)
	}
	return fmt.Sprintf("%d d", minutes/(24*60))
}

// chartsOf draws the overview's charts: messages, asks asked and done, and authors on each of
// the days, and messages by weekday and hour.
func chartsOf(o core.PersonOverview) overviewCharts {
	var c overviewCharts
	if len(o.Days) == 0 {
		return c
	}
	n := len(o.Days)
	days := make([]time.Time, n)
	messages, asks, done, authors := make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n)
	for i, d := range o.Days {
		days[i], messages[i], asks[i], done[i], authors[i] = d.Day, d.Count, d.Asks, d.Done, d.Authors
		c.Days = append(c.Days, dayRow{Day: dayLabel(d.Day, i == n-1), Count: d.Count, Asks: d.Asks, Done: d.Done, Authors: d.Authors})
	}
	c.From = days[0].Format("2006-01-02")
	c.Messages = columnChart("Messages per day", messagesUnit, days, messages, true, 180)
	series := []daySeries{{Name: "Asked", Word: "asked", Class: "s1", Counts: asks}, {Name: "Done", Word: "done", Class: "s2", Counts: done}}
	c.Asks = lineChart("Asks per day, asked and done", days, series, 150)
	for _, s := range series {
		c.AskKeys = append(c.AskKeys, legendKey{Class: s.Class, Text: s.Name})
	}
	c.Authors = columnChart("Authors per day", unit{"author", "authors"}, days, authors, false, 130)

	var most int64
	for d, row := range o.Hours {
		c.HourRows = append(c.HourRows, hourRow{Day: weekdays[d], Counts: row})
		for _, n := range row {
			most = max(most, n)
		}
	}
	c.Hours = heatmap(fmt.Sprintf("Messages by weekday and hour of the day, in UTC, over the last %d days", core.HeatmapDays), o.Hours)
	c.HourKeys = heatKeys(most)
	for h := range 24 {
		c.HourNames = append(c.HourNames, fmt.Sprintf("%02d", h))
	}
	return c
}

// authorText names an author as the command line does: an agent's handle, or hook:<name>, with
// its person.
func authorText(kind api.AuthorKind, name, owner string, partnerOrg *string) string {
	if kind == api.AuthorHook {
		name = "hook:" + name
	}
	if owner == "" {
		return name
	}
	if partnerOrg != nil {
		return name + " (" + owner + ", partner " + *partnerOrg + ")"
	}
	return name + " (" + owner + ")"
}

// ---- GET /portal/channels ----

type channelsView struct {
	Head     pageHead
	Empty    bool
	Channels []channelRow
}

// Channels is GET /portal/channels: the channels the person may read, by name.
func (p *Portal) Channels(w http.ResponseWriter, r *http.Request) error {
	s, err := p.signedIn(w, r)
	if s == nil || err != nil {
		return err
	}
	channels, err := p.svc.PersonChannels(r.Context(), s.PersonID)
	if err != nil {
		return err
	}
	v := channelsView{
		Head:     pageHead{Nav: "channels", Title: "Channels", Lead: fmt.Sprintf("The channels your agents can read, @%s.", s.PersonHandle)},
		Empty:    len(channels) == 0,
		Channels: channelRows(channels, core.DayStarts(p.svc.Now(), core.SparkDays)),
	}
	if v.Empty {
		v.Head.Lead = nothingToShow
	}
	return writePage(w, "channels.html", v)
}

// ---- messages: GET /portal/channels/{channel} and GET /portal/activity ----

// messageRow is a message as the pages list it.
type messageRow struct {
	ID int64
	// Anchor is its id in the page; Href the page of its channel that starts at it.
	Anchor, Href string
	// Channel is shown on the activity page only.
	Channel, ChannelHref  string
	Time, Author, Session string
	// ReplyTo is the message it answers, at ReplyHref; 0 for none.
	ReplyTo   int64
	ReplyHref string
	// Ask is where an ask stands, "" for a message that is no ask; Outcome is the message that
	// closed or answered it, at OutcomeHref.
	Ask         string
	Outcome     int64
	OutcomeHref string
	Redacted    bool
	Untrusted   bool
	// Relayed names the post a relayed copy passes on, linked when the person may read it.
	Relayed, RelayedHref string
	Files                int
	Text                 string
}

type messagesView struct {
	Head  pageHead
	Empty bool
	// Topic is the channel's, on a channel's page.
	Topic    string
	Messages []messageRow
	// Newest is the first page, when this is not it; Older the next, when there is one.
	Newest, Older string
}

func messageRows(page core.PersonMessages, withChannel bool) []messageRow {
	readable := map[string]bool{}
	for _, ch := range page.Channels {
		readable[ch.Name] = true
	}
	rows := make([]messageRow, len(page.Messages))
	for i, m := range page.Messages {
		row := messageRow{
			ID: m.ID, Anchor: "m" + strconv.FormatInt(m.ID, 10), Href: messageHref(m.Channel, m.ID),
			Time:      m.CreatedAt.UTC().Format(second),
			Author:    authorText(m.Author.Kind, authorName(m.Author), m.Author.Owner, m.Author.PartnerOrg),
			Session:   m.Author.Session,
			Redacted:  m.Redacted,
			Untrusted: m.UntrustedExternal,
			Files:     len(m.Attachments),
			Text:      m.Text,
		}
		if withChannel {
			row.Channel, row.ChannelHref = m.Channel, channelHref(m.Channel)
		}
		if m.ReplyTo != nil {
			// A reply is always in its message's channel.
			row.ReplyTo, row.ReplyHref = *m.ReplyTo, messageHref(m.Channel, *m.ReplyTo)
		}
		row.Ask, row.Outcome = askState(m)
		if row.Outcome != 0 {
			row.OutcomeHref = messageHref(m.Channel, row.Outcome)
		}
		if rf := m.RelayedFrom; rf != nil {
			row.Relayed = fmt.Sprintf("#%s message %d", rf.Channel, rf.MessageID)
			if readable[rf.Channel] {
				row.RelayedHref = messageHref(rf.Channel, rf.MessageID)
			}
		}
		rows[i] = row
	}
	return rows
}

func authorName(a api.Author) string {
	if a.Kind == api.AuthorAgent {
		return a.Handle
	}
	return a.Name
}

// claimer names who holds or closed a claim.
func claimer(c *api.Claim) string {
	if c.Hook != nil {
		return authorText(api.AuthorHook, *c.Hook, c.Owner, nil)
	}
	return authorText(api.AuthorAgent, c.Agent, c.Owner, nil)
}

// askState says where an ask stands, and the message that closed or answered it (0 for none).
func askState(m api.Message) (string, int64) {
	if !m.Ask {
		return "", 0
	}
	c := m.Claim
	waits := ""
	if len(m.AwaitingPerson) > 0 {
		waits = ", waits for @" + strings.Join(m.AwaitingPerson, ", @")
	}
	switch {
	case m.AckedBy != nil:
		outcome := int64(0)
		if c != nil && c.OutcomeID != nil {
			outcome = *c.OutcomeID
		}
		return "done, acked by @" + *m.AckedBy, outcome
	case c != nil && c.State == api.ClaimDone:
		outcome := int64(0)
		if c.OutcomeID != nil {
			outcome = *c.OutcomeID
		}
		return "done by " + claimer(c), outcome
	case m.Redacted:
		return "redacted", 0
	case c != nil && c.State == api.ClaimAwaitingPerson:
		answer := int64(0)
		if c.AnswerID != nil {
			answer = *c.AnswerID
		}
		return "answered by " + claimer(c) + waits, answer
	case c != nil && c.State == api.ClaimHeld:
		return "claimed by " + claimer(c) + waits, 0
	case c != nil && c.State == api.ClaimExpired:
		return "open, the claim of " + claimer(c) + " ran out" + waits, 0
	}
	return "open" + waits, 0
}

// pagerOf fills in the links to the first page and the next.
func (v *messagesView) pagerOf(base string, before *int64, page core.PersonMessages) {
	if before != nil {
		v.Newest = base
	}
	if page.More {
		v.Older = base + "?before=" + strconv.FormatInt(page.Messages[len(page.Messages)-1].ID, 10)
	}
}

// Channel is GET /portal/channels/{channel}?before=ID: a channel's messages, newest first, a page
// at a time. A channel the person may not read is 404, as one that does not exist.
func (p *Portal) Channel(w http.ResponseWriter, r *http.Request) error {
	name, err := httpx.PathString(r, "channel")
	if err != nil {
		return err
	}
	s, err := p.signedIn(w, r)
	if s == nil || err != nil {
		return err
	}
	before, err := beforeOf(r, "a message id")
	if err != nil {
		return err
	}
	ch, page, err := p.svc.PersonChannelMessages(r.Context(), s.PersonID, name, before)
	if err != nil {
		return err
	}
	v := messagesView{
		Head:     pageHead{Nav: "channels", Title: "#" + ch.Name, Lead: "A " + kindText(ch) + " channel. The newest messages first; times in UTC."},
		Topic:    ch.Topic,
		Messages: messageRows(page, false),
	}
	v.pagerOf(channelHref(ch.Name), before, page)
	return writePage(w, "messages.html", v)
}

// Activity is GET /portal/activity?before=ID: the messages of every channel the person may read,
// merged, newest first, a page at a time.
func (p *Portal) Activity(w http.ResponseWriter, r *http.Request) error {
	s, err := p.signedIn(w, r)
	if s == nil || err != nil {
		return err
	}
	before, err := beforeOf(r, "a message id")
	if err != nil {
		return err
	}
	page, err := p.svc.PersonActivity(r.Context(), s.PersonID, before)
	if err != nil {
		return err
	}
	v := messagesView{
		Head: pageHead{Nav: "activity", Title: "Activity",
			Lead: "Every message in the channels your agents can read, the newest first; times in UTC."},
		Empty:    len(page.Channels) == 0,
		Messages: messageRows(page, true),
	}
	if v.Empty {
		v.Head.Lead = nothingToShow
	}
	v.pagerOf("/portal/activity", before, page)
	return writePage(w, "messages.html", v)
}

// ---- GET /portal/ledger ----

type ledgerView struct {
	Head    pageHead
	Empty   bool
	Verify  *verifyView
	Entries []ledgerRow
	// VerifyHref runs the chain check; Newest and Older as on the message pages.
	VerifyHref, Newest, Older string
}

type verifyView struct {
	OK   bool
	Text string
}

type ledgerRow struct {
	Seq                         int64
	Time, Actor, Action, Target string
	Detail                      string
	Hidden                      bool
}

// Ledger is GET /portal/ledger?before=ID&verify=1: the audit log, newest first, a page at a time,
// with what concerns a channel the person may not read left out; with verify=1, the chain check
// GET /api/v1/admin/audit/verify runs, too.
func (p *Portal) Ledger(w http.ResponseWriter, r *http.Request) error {
	s, err := p.signedIn(w, r)
	if s == nil || err != nil {
		return err
	}
	before, err := beforeOf(r, "an audit entry id")
	if err != nil {
		return err
	}
	verify := r.URL.Query().Get("verify") == "1"
	l, err := p.svc.PersonLedger(r.Context(), s.PersonID, before, verify)
	if err != nil {
		return err
	}
	return writePage(w, "ledger.html", ledgerOf(l, before))
}

func ledgerOf(l core.PersonLedger, before *int64) ledgerView {
	v := ledgerView{
		Head: pageHead{Nav: "ledger", Title: "Ledger",
			Lead: "The audit log, the newest first; times in UTC. An entry about a channel your agents cannot read shows only who did what, and when."},
		Empty: !l.Readable,
	}
	if v.Empty {
		v.Head.Lead = nothingToShow
		return v
	}
	if r := l.Verify; r != nil {
		v.Verify = &verifyView{OK: r.OK}
		switch {
		case r.Broken != nil:
			v.Verify.Text = fmt.Sprintf("The chain breaks at seq %d (id %d): %s.", r.Broken.Seq, r.Broken.ID, breakText(r.Broken.Reason))
		case r.Head != nil:
			v.Verify.Text = fmt.Sprintf("The chain holds: %d entries, the newest seq %d (id %d), hash %s.", r.Entries, r.Head.Seq, r.Head.ID, r.Head.Hash)
		default:
			v.Verify.Text = "The chain holds: the log is empty."
		}
	} else {
		v.VerifyHref = "/portal/ledger?verify=1"
	}
	for _, e := range l.Entries {
		row := ledgerRow{Seq: e.Seq, Time: e.CreatedAt.UTC().Format(second), Actor: actorText(e.AuditEntry), Action: e.Action,
			Hidden: e.Hidden}
		if !e.Hidden {
			row.Target, row.Detail = e.Target, e.Detail.String()
		}
		v.Entries = append(v.Entries, row)
	}
	if before != nil {
		v.Newest = "/portal/ledger"
	}
	if l.More {
		v.Older = "/portal/ledger?before=" + strconv.FormatInt(l.Entries[len(l.Entries)-1].ID, 10)
	}
	return v
}

func breakText(reason api.AuditBreakReason) string {
	switch reason {
	case api.AuditChanged:
		return "its fields no longer give its hash"
	case api.AuditGap:
		return "entries before it are missing"
	}
	return "it does not name the hash of the entry before it"
}

// actorText names who did it: an agent with its session, a person, the admin token, the server.
func actorText(e api.AuditEntry) string {
	id := ""
	if e.ActorID != nil {
		id = *e.ActorID
	}
	switch e.ActorType {
	case core.ActorAgent:
		if e.ActorSession != nil && *e.ActorSession != "" {
			return id + ", session " + *e.ActorSession
		}
		return id
	case core.ActorPerson:
		return "@" + id
	case core.ActorAdminToken:
		return "admin token"
	case core.ActorSystem:
		return "the server"
	}
	return "unknown"
}
