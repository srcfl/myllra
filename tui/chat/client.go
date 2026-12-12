package chat

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
)

// Timing is how often the client does what. The zero value of a field means its default.
type Timing struct {
	// List is how often the channel list is read while the feed is not open, ListLive while it is.
	List, ListLive time.Duration
	// LastPause is the longest pause while the server cannot be reached.
	LastPause time.Duration
	// Who is how often people and agents are read again.
	Who time.Duration
	// Refresh is how often the channel in view is read again. A message's text never changes, but
	// an ask is taken and done, and a message can be redacted.
	Refresh time.Duration
	// FeedAgain is how long after a server had no feed it is asked again.
	FeedAgain time.Duration
	// SendPause is the first pause before a send that got no answer goes out again; it doubles.
	SendPause time.Duration
	// Save is how long a change waits before it is written to the cache.
	Save time.Duration
}

func (t Timing) orDefaults() Timing {
	for _, f := range []struct {
		at *time.Duration
		or time.Duration
	}{
		{&t.List, 2 * time.Second}, {&t.ListLive, 30 * time.Second}, {&t.LastPause, 30 * time.Second},
		{&t.Who, time.Minute}, {&t.Refresh, 15 * time.Second}, {&t.FeedAgain, 5 * time.Minute},
		{&t.SendPause, time.Second}, {&t.Save, 3 * time.Second},
	} {
		if *f.at == 0 {
			*f.at = f.or
		}
	}
	return t
}

const (
	// pageSize is how many messages one look back fetches, and newSize how many new ones at most.
	pageSize = 50
	newSize  = 200
	// readsAtOnce bounds the reads under way together, so a start with many channels does not take
	// the server by storm.
	readsAtOnce = 6
	// feedLasted is how long a feed must have been open for its end to be nothing unusual.
	feedLasted = 5 * time.Second
)

// Options are what New needs besides the server.
type Options struct {
	// Cache keeps messages between runs; nil keeps nothing.
	Cache *Cache
	// Session is the label the client writes in, as it goes to the server.
	Session string
	Timing  Timing
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Client is a chat client. Its methods may be called from any goroutine and none of them waits for
// the network, but for Run and Drain.
type Client struct {
	srv    Server
	cache  *Cache
	timing Timing
	now    func() time.Time
	// changes holds at most one signal: something is different since it was last taken.
	changes chan struct{}
	// listNow and sendNow wake the loops.
	listNow, sendNow chan struct{}
	olderOf          chan string

	mu     sync.Mutex
	store  store
	outbox []*Pending
	// rounds is closed and replaced each time the channel list has been read, which heard counts.
	rounds chan struct{}
	heard  int
	focus  Target
	link   Link
	// feedUp: the feed is open. feedFailed: it has been tried and was not, or broke.
	feedUp, feedFailed bool
	notice             Notice
	saved              bool // the cache has all there is
	whoAt              time.Time
}

// LinkState is how the client gets what is new.
type LinkState int

const (
	Connecting LinkState = iota // nothing heard from the server yet
	Live                        // the feed is open
	Polling                     // the server is asked every few seconds
	Offline                     // the server does not answer; Link.Problem says why
)

// Link is the connection as it stands.
type Link struct {
	State   LinkState
	Problem string
}

// Notice is something the person should know of, such as that a message did not reach someone. Seq
// goes up with each.
type Notice struct {
	Seq  int
	Text string
	Bad  bool
}

// State is all there is to show around the messages.
type State struct {
	// Me is nil until the server, or the cache, has said who the agent is.
	Me            *api.Me
	Conversations []Conversation
	Link          Link
	Notice        Notice
	// Sending is how many messages are on their way, and Failed how many were not sent.
	Sending, Failed int
}

// Page is what a conversation shows.
type Page struct {
	// Messages are oldest first. Neither the slice nor what it points to ever changes.
	Messages []*api.Message
	// Pending are the person's messages the server has not confirmed, in the order they were written.
	Pending []Pending
	// Loading: the newest messages are not in yet. More: there are older ones that Older fetches,
	// and LoadingOlder: it is doing so.
	Loading, More, LoadingOlder bool
	// OlderFailed stops automatic prefetch until another call to Older.
	OlderFailed bool
	// FirstUnseen is the first message no one has had on the screen yet, 0 when there is none.
	FirstUnseen int64
}

// New is a client that shows what the cache has and nothing more until Run.
func New(srv Server, o Options) *Client {
	c := &Client{
		srv: srv, cache: o.Cache, timing: o.Timing.orDefaults(), now: o.Now, store: newStore(),
		changes: make(chan struct{}, 1), listNow: make(chan struct{}, 1), sendNow: make(chan struct{}, 1),
		olderOf: make(chan string, 16), rounds: make(chan struct{}), saved: true,
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.cache != nil {
		c.restore(c.cache.load())
	}
	if c.store.me != nil {
		c.store.me.Session = o.Session
	}
	return c
}

// ---- for the frontend ----

// Changes gets a signal when State or Messages may answer otherwise than before. Signals that are
// not taken become one.
func (c *Client) Changes() <-chan struct{} { return c.changes }

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// changed is called with the lock held by whoever changed something worth showing.
func (c *Client) changed() {
	c.saved = false
	wake(c.changes)
}

// State is what there is to show around the messages.
func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := State{Me: c.store.me, Conversations: c.store.conversations(c.now()), Link: c.link, Notice: c.notice}
	for _, p := range c.outbox {
		switch {
		case p.Problem != "":
			st.Failed++
		case p.confirmed == 0:
			st.Sending++
		}
	}
	return st
}

// Messages is what the conversation t shows.
func (c *Client) Messages(t Target) Page {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := Page{Messages: c.store.visible(t)}
	for _, out := range c.outbox {
		if out.confirmed == 0 && (t.Kind == All || t == out.To || t == Target{Channel, out.Channel}) {
			p.Pending = append(p.Pending, *out)
		}
	}
	name := t.Name
	if t.Kind != Channel {
		name, _ = c.store.shallowest()
		p.Loading = len(c.store.channels) == 0
		for _, ch := range c.store.channels {
			p.Loading = p.Loading || !c.store.spans[ch.Name].loaded
		}
	}
	if sp := c.store.spans[name]; sp != nil {
		p.Loading = p.Loading || !sp.loaded
		p.More, p.LoadingOlder = sp.loaded && !sp.Whole, sp.older
		p.OlderFailed = sp.olderFailed
	}
	for _, m := range p.Messages {
		if c.store.unseen[m.ID] {
			p.FirstUnseen = m.ID
			break
		}
	}
	return p
}

// Message is a message that is loaded, or nil.
func (c *Client) Message(id int64) *api.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.store.byID[id]
}

// Focus says which conversation the person looks at: its asks are kept up to date.
func (c *Client) Focus(t Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.focus = t
}

// Seen says that the person has had the messages of t up to upTo on the screen. One that is seen in
// one conversation is seen in all.
func (c *Client) Seen(t Target, upTo int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	holds, any := c.store.holder(t), false
	for id := range c.store.unseen {
		if id <= upTo && holds(c.store.byID[id]) {
			delete(c.store.unseen, id)
			any = true
		}
	}
	if any {
		c.changed()
	}
}

// Older asks for the page before what t shows: of the channel, or in a merged conversation of the
// channel that reaches back the least, since that one hides the others' older messages.
func (c *Client) Older(t Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name := t.Name
	if t.Kind != Channel {
		name, _ = c.store.shallowest()
	}
	sp := c.store.spans[name]
	if sp == nil || !sp.fresh || sp.Whole || sp.older {
		return
	}
	select {
	case c.olderOf <- name:
		sp.older, sp.olderFailed = true, false
		c.changed()
	default:
	}
}

// Refresh asks the server for what is new now.
func (c *Client) Refresh() { wake(c.listNow) }

func (c *Client) note(bad bool, text string) {
	c.notice = Notice{Seq: c.notice.Seq + 1, Text: text, Bad: bad}
	c.changed()
}

// ---- the loops ----

// Run keeps the client up to date and sends what is written until ctx ends. It returns an error only
// when the server refuses the key at the first question; everything else it tries again.
func (c *Client) Run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var loops sync.WaitGroup
	for _, loop := range []func(context.Context){c.follow, c.sendAll, c.readOlder, c.refresh, c.save} {
		loops.Go(func() { loop(ctx) })
	}
	err := c.keepList(ctx)
	stop()
	loops.Wait()
	return err
}

// rest waits for d, or less when early gets a signal; it reports false when ctx has ended.
func rest(ctx context.Context, d time.Duration, early <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	case <-early:
	}
	return ctx.Err() == nil
}

// keepList reads the channel list again and again, and each channel that has something new.
func (c *Client) keepList(ctx context.Context) error {
	failures := 0
	for {
		err := c.round(ctx)
		if ctx.Err() != nil {
			return nil
		}
		c.mu.Lock()
		refused := c.heard == 0 && isRefusal(err)
		pause := c.timing.List
		if err != nil {
			failures++
			pause = min(c.timing.List<<min(failures, 5), c.timing.LastPause)
			if !c.feedUp {
				c.link = Link{State: Offline, Problem: err.Error()}
				c.changed()
			}
		} else {
			failures = 0
			c.heard++
			if c.feedUp {
				pause = c.timing.ListLive
			}
			c.showLink()
			close(c.rounds)
			c.rounds = make(chan struct{})
		}
		c.mu.Unlock()
		if refused {
			return err
		}
		if !rest(ctx, pause, c.listNow) {
			return nil
		}
	}
}

// showLink sets the link after something worked. At the start the feed opens a moment after the first
// list is in, and the client is still connecting until then; one that takes longer than a few rounds
// is stuck, behind a proxy that holds it back for one. The lock is held.
func (c *Client) showLink() {
	link := Link{State: Connecting}
	if c.feedUp {
		link.State = Live
	} else if c.feedFailed || c.heard > 3 {
		link.State = Polling
	}
	if c.link != link {
		c.link = link
		c.changed()
	}
}

// round reads who the agent is (once), the people (now and then) and the channel list, all at the
// same time, and then each channel that is new or has something new.
func (c *Client) round(ctx context.Context) error {
	c.mu.Lock()
	askWho := c.now().Sub(c.whoAt) >= c.timing.Who
	c.mu.Unlock()

	var (
		asks              sync.WaitGroup
		me                client.Reply[api.Me]
		who               client.Reply[api.Who]
		list              client.Reply[api.ChannelsResponse]
		meErr, whoErr, ce error
	)
	if askWho {
		asks.Go(func() { me, meErr = c.srv.Me(ctx) })
		asks.Go(func() { who, whoErr = c.srv.Who(ctx, &api.WhoQuery{}) })
	}
	asks.Go(func() { list, ce = c.srv.Channels(ctx) })
	asks.Wait()
	for _, err := range []error{meErr, whoErr, ce} {
		if err != nil {
			return err
		}
	}

	c.mu.Lock()
	if askWho {
		if old := c.store.me; old != nil && old.Agent.Handle != me.Value.Agent.Handle {
			// The key now belongs to another agent, which may not read the same channels.
			c.store, c.outbox = newStore(), nil
		}
		c.store.me, c.store.persons, c.whoAt = &me.Value, who.Value.Persons, c.now()
	}
	c.store.setChannels(list.Value.Channels)
	var reads []string
	for _, ch := range c.store.channels {
		if sp := c.store.spans[ch.Name]; !sp.fresh || ch.LastMessageID != nil && *ch.LastMessageID > sp.Newest {
			reads = append(reads, ch.Name)
		}
	}
	// What the person looks at comes first.
	if i := slices.Index(reads, c.focus.Name); c.focus.Kind == Channel && i > 0 {
		reads[0], reads[i] = reads[i], reads[0]
	}
	c.changed()
	c.mu.Unlock()
	return c.readEach(ctx, reads)
}

// readEach brings the channels up to date, a few at a time, and gives the first error.
func (c *Client) readEach(ctx context.Context, channels []string) error {
	var (
		reads sync.WaitGroup
		slots = make(chan struct{}, readsAtOnce)
		errs  = make([]error, len(channels))
	)
	for i, name := range channels {
		slots <- struct{}{}
		reads.Go(func() {
			defer func() { <-slots }()
			errs[i] = c.readNew(ctx, name)
		})
	}
	reads.Wait()
	for _, err := range errs {
		// A channel the agent was just shut out of is gone from the next list.
		if err != nil && !hasNoFeed(err) && !isRefusal(err) {
			return err
		}
	}
	return nil
}

// readNew reads what a channel has that the client lacks: what came after the newest message, or its
// newest page when nothing is loaded or too much has come.
func (c *Client) readNew(ctx context.Context, channel string) error {
	c.mu.Lock()
	sp := c.store.spans[channel]
	if sp == nil {
		c.mu.Unlock()
		return nil
	}
	after, more := sp.Newest, sp.fresh && sp.Newest > 0
	c.mu.Unlock()
	if more {
		page, err := c.read(ctx, channel, &api.ReadQuery{After: &after}, newSize)
		if err != nil {
			return err
		}
		c.mu.Lock()
		all := c.store.takeNewer(channel, page, newSize)
		c.changed()
		c.mu.Unlock()
		if all {
			return nil
		}
	}
	return c.readNewest(ctx, channel)
}

func (c *Client) readNewest(ctx context.Context, channel string) error {
	page, err := c.read(ctx, channel, &api.ReadQuery{}, pageSize)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.takeNewest(channel, page, pageSize) {
		c.changed()
	}
	return nil
}

func (c *Client) read(ctx context.Context, channel string, q *api.ReadQuery, limit uint32) ([]api.Message, error) {
	q.Limit = &limit
	got, err := c.srv.Read(ctx, channel, q)
	return got.Value.Messages, err
}

// readOlder reads the pages Older asked for.
func (c *Client) readOlder(ctx context.Context) {
	for {
		var channel string
		select {
		case <-ctx.Done():
			return
		case channel = <-c.olderOf:
		}
		c.mu.Lock()
		var before int64
		if sp := c.store.spans[channel]; sp != nil {
			before = sp.Oldest
		}
		c.mu.Unlock()
		page, err := c.read(ctx, channel, &api.ReadQuery{Before: &before}, pageSize)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		if err != nil {
			c.note(true, "could not load older messages: "+err.Error())
		} else {
			c.store.takeOlder(channel, page, pageSize)
		}
		if sp := c.store.spans[channel]; sp != nil {
			sp.older, sp.olderFailed = false, err != nil
		}
		c.changed()
		c.mu.Unlock()
	}
}

// refresh reads the newest page of a channel in view again now and then.
func (c *Client) refresh(ctx context.Context) {
	last := int64(0)
	for rest(ctx, c.timing.Refresh, nil) {
		c.mu.Lock()
		channel := ""
		channel, last = c.store.toRefresh(c.focus, last)
		c.mu.Unlock()
		if channel != "" {
			// A failure shows in the next round.
			_ = c.readNewest(ctx, channel)
		}
	}
}

// toRefresh is the channel to read again now: the one in view, or in a merged view the channel of the
// next ask there above last that is not done, one after the other.
func (s *store) toRefresh(t Target, last int64) (string, int64) {
	if t.Kind == Channel {
		if sp := s.spans[t.Name]; sp != nil && sp.fresh && sp.Newest > 0 {
			return t.Name, 0
		}
		return "", 0
	}
	first := ""
	for _, m := range s.visible(t) {
		if !m.Ask || m.Redacted || m.Claim != nil && m.Claim.State == api.ClaimDone || m.AckedBy != nil {
			continue
		}
		if m.ID > last {
			return m.Channel, m.ID
		}
		if first == "" {
			first = m.Channel
		}
	}
	return first, 0
}

// ---- the feed ----

// follow keeps the feed open. It starts once the channel list is in, after the newest message the list
// names: what came before that the round reads. After a failure it waits for a round that works, which
// also covers what the feed missed.
func (c *Client) follow(ctx context.Context) {
	c.mu.Lock()
	heard := c.heard > 0
	c.mu.Unlock()
	if !heard && !c.awaitRound(ctx) {
		return
	}
	for {
		c.mu.Lock()
		after := c.store.top
		c.mu.Unlock()
		var opened time.Time
		err := c.srv.Feed(ctx, after, func() {
			opened = time.Now()
			c.setFeed(true)
		}, c.fromFeed)
		if ctx.Err() != nil {
			return
		}
		lasted := !opened.IsZero() && time.Since(opened) >= feedLasted
		if err == nil && lasted {
			continue // the server ends every feed after a while
		}
		c.setFeed(false)
		if hasNoFeed(err) {
			if !rest(ctx, c.timing.FeedAgain, nil) {
				return
			}
		}
		if !rest(ctx, c.timing.List, nil) || !c.awaitRound(ctx) {
			return
		}
	}
}

// awaitRound waits until the channel list has been read once more.
func (c *Client) awaitRound(ctx context.Context) bool {
	c.mu.Lock()
	next := c.rounds
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-next:
		return true
	}
}

func (c *Client) setFeed(up bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.feedUp
	c.feedUp, c.feedFailed = up, c.feedFailed || !up
	if up || c.link.State != Offline {
		c.showLink()
	}
	if was == up {
		return
	}
	// Either way the pause of keepList is another now.
	wake(c.listNow)
}

func (c *Client) fromFeed(e client.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.spans[e.Message.Channel] == nil {
		// A channel made since the list was read.
		c.store.top = max(c.store.top, e.Message.ID)
		wake(c.listNow)
		return nil
	}
	c.confirm(&e.Message)
	if c.store.add([]api.Message{e.Message}) {
		c.changed()
	}
	return nil
}
