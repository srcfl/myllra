package chat

import (
	"cmp"
	"slices"

	"github.com/srcfl/myllra/internal/api"
)

// keepInMemory is how many messages of one channel stay loaded while new ones come in.
const keepInMemory = 5000

// span is how much of a channel is loaded.
type span struct {
	// Oldest and Newest are the ids that page reads have covered, without a gap between them. A
	// message from the feed or from a post of ours may lie above Newest until a read gets there.
	Oldest int64 `json:"oldest"`
	Newest int64 `json:"newest"`
	// Whole: the channel has nothing older than Oldest.
	Whole bool `json:"whole"`

	olderFailed bool // wait for the person to scroll again before retrying

	loaded bool // there is something to show, if only from the cache
	fresh  bool // read from the server since the start
	older  bool // a read for older messages is under way
	pushed int  // new messages since the last check of the memory limit
}

// store is what the client knows. Its caller holds the lock. A message in it never changes: one
// that has (an ask that was claimed) is replaced, so a frontend may keep the pointers it got.
type store struct {
	me       *api.Me
	persons  []api.PersonInfo
	channels []api.ChannelInfo

	messages []*api.Message // by id
	byID     map[int64]*api.Message
	spans    map[string]*span
	// unseen are the messages that came after startID and that no one has had on the screen.
	unseen  map[int64]bool
	startID int64
	// top is the newest id there is, as far as the client has heard.
	top int64
}

func newStore() store {
	return store{byID: map[int64]*api.Message{}, spans: map[string]*span{}, unseen: map[int64]bool{}}
}

// setChannels takes a new channel list. A channel that is gone from it is one the agent may no
// longer read, so its messages go too.
func (s *store) setChannels(channels []api.ChannelInfo) {
	first := s.channels == nil && s.top == 0
	s.channels = channels
	there := map[string]bool{}
	for _, c := range channels {
		there[c.Name] = true
		if s.spans[c.Name] == nil {
			s.spans[c.Name] = &span{}
		}
		if c.LastMessageID != nil {
			s.top = max(s.top, *c.LastMessageID)
		} else if s.spans[c.Name].Newest == 0 {
			// A list requested before the first push can still say empty.
			*s.spans[c.Name] = span{loaded: true, fresh: true, Whole: true}
		}
	}
	if first {
		s.startID = s.top
	}
	for name := range s.spans {
		if !there[name] {
			delete(s.spans, name)
			s.drop(func(m *api.Message) bool { return m.Channel == name })
		}
	}
}

// drop forgets the messages that gone holds for.
func (s *store) drop(gone func(*api.Message) bool) {
	// A new slice: a frontend may still read the old one.
	kept := make([]*api.Message, 0, len(s.messages))
	for _, m := range s.messages {
		if !gone(m) {
			kept = append(kept, m)
			continue
		}
		delete(s.byID, m.ID)
		delete(s.unseen, m.ID)
	}
	s.messages = kept
}

// add takes messages in, each once, and reports whether anything is new or different.
func (s *store) add(list []api.Message) bool {
	grew, sorted, replaced := false, true, false
	for _, m := range list {
		if s.spans[m.Channel] == nil {
			continue
		}
		s.top = max(s.top, m.ID)
		if old := s.byID[m.ID]; old != nil {
			if !sameMessage(old, &m) {
				s.byID[m.ID], replaced = &m, true
			}
			continue
		}
		if n := len(s.messages); n > 0 && s.messages[n-1].ID > m.ID {
			sorted = false
		}
		s.byID[m.ID], s.messages, grew = &m, append(s.messages, &m), true
		if m.ID > s.startID && !s.wroteHere(&m) {
			s.unseen[m.ID] = true
		}
	}
	// A frontend may still read the slice it got, so it is never changed in place.
	if replaced {
		s.messages = slices.Clone(s.messages)
		for i, m := range s.messages {
			s.messages[i] = s.byID[m.ID]
		}
	}
	if !sorted {
		s.messages = slices.Clone(s.messages)
		slices.SortFunc(s.messages, func(a, b *api.Message) int { return cmp.Compare(a.ID, b.ID) })
	}
	return grew || replaced
}

// sameMessage reports whether what can change of a message has not: its text goes when it is
// redacted, and an ask is claimed, answered and done.
func sameMessage(a, b *api.Message) bool {
	claim := func(m *api.Message) api.Claim {
		if m.Claim == nil {
			return api.Claim{}
		}
		return *m.Claim
	}
	gate := func(m *api.Message) api.GateStatus {
		if m.GateStatus == nil {
			return ""
		}
		return *m.GateStatus
	}
	ca, cb := claim(a), claim(b)
	return a.Redacted == b.Redacted && a.Text == b.Text && (a.Claim == nil) == (b.Claim == nil) &&
		ca.State == cb.State && ca.Agent == cb.Agent && ca.ExpiresAt.Equal(cb.ExpiresAt) &&
		(a.AckedBy == nil) == (b.AckedBy == nil) && slices.Equal(a.AwaitingPerson, b.AwaitingPerson) &&
		gate(a) == gate(b) && slices.Equal(a.Attachments, b.Attachments)
}

func (s *store) find(id int64) (int, bool) {
	return slices.BinarySearchFunc(s.messages, id, func(m *api.Message, id int64) int { return cmp.Compare(m.ID, id) })
}

// takeNewest takes the newest page of a channel, read with limit. What is loaded below it stays only
// if no message can be missing between them and it came from the server in this run: a message from
// the cache may have been redacted since.
func (s *store) takeNewest(channel string, page []api.Message, limit int) bool {
	sp := s.spans[channel]
	if sp == nil {
		return false
	}
	changed := !sp.fresh || !sp.loaded
	first := int64(0)
	if len(page) > 0 {
		first = page[0].ID
	}
	switch {
	case len(page) < limit:
		sp.Oldest, sp.Whole = first, true
	case !sp.fresh || first > sp.Newest:
		s.drop(func(m *api.Message) bool { return m.Channel == channel && m.ID < first })
		sp.Oldest, sp.Whole = first, false
	}
	if n := len(page); n > 0 {
		sp.Newest = max(sp.Newest, page[n-1].ID)
	}
	sp.loaded, sp.fresh = true, true
	return s.add(page) || changed
}

// takeNewer takes what came after the span's newest message. It reports false, and takes nothing,
// when the page is full: more may have come than is worth catching up with, so the caller reads the
// newest page instead.
func (s *store) takeNewer(channel string, page []api.Message, limit int) (all bool) {
	sp := s.spans[channel]
	if sp == nil || len(page) == limit {
		return sp == nil
	}
	if n := len(page); n > 0 {
		sp.Newest = max(sp.Newest, page[n-1].ID)
		if sp.Oldest == 0 {
			sp.Oldest = page[0].ID
		}
	}
	s.add(page)
	s.trim(channel)
	return true
}

func (s *store) takeOlder(channel string, page []api.Message, limit int) {
	sp := s.spans[channel]
	if sp == nil {
		return
	}
	sp.Whole = len(page) < limit
	if len(page) > 0 {
		sp.Oldest = min(sp.Oldest, page[0].ID)
	}
	s.add(page)
}

// trim forgets the oldest messages of a channel that has grown past keepInMemory.
func (s *store) trim(channel string) {
	n := 0
	for i := len(s.messages) - 1; i >= 0; i-- {
		if s.messages[i].Channel != channel {
			continue
		}
		if n++; n == keepInMemory {
			first := s.messages[i].ID
			s.drop(func(m *api.Message) bool { return m.Channel == channel && m.ID < first })
			if sp := s.spans[channel]; sp.Oldest < first {
				sp.Oldest, sp.Whole = first, false
			}
			return
		}
	}
}

// wroteHere reports whether m came from this agent in this session.
func (s *store) wroteHere(m *api.Message) bool {
	return s.me != nil && m.Author.Kind == api.AuthorAgent && m.Author.Handle == s.me.Agent.Handle && m.Author.Session == s.me.Session
}

// shallowest is the channel whose loaded messages reach back the least, and its oldest id; "" and
// 0 when every channel is loaded to its start.
func (s *store) shallowest() (string, int64) {
	name, floor := "", int64(0)
	for _, c := range s.channels {
		if sp := s.spans[c.Name]; sp.loaded && !sp.Whole && sp.Oldest > floor {
			name, floor = c.Name, sp.Oldest
		}
	}
	return name, floor
}
