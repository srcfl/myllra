package chat

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/srcfl/myllra/internal/api"
)

// Kind is what a conversation is with.
type Kind int

const (
	All     Kind = iota // every channel, merged
	Channel             // one channel
	Agent               // one of the person's own agents
	Person              // another person, through their agents
)

// Target names a conversation: a channel's real name, or the handle of an agent or a person. The
// zero Target is all traffic.
type Target struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

// Conversation is one line of the list of conversations. Its texts are as the server gave them: a
// frontend makes them safe to draw.
type Conversation struct {
	Target
	Label string
	// About is the channel's topic, or what is known of the agent or person.
	About string
	// Own: the person's own channel, where they reach all their agents.
	Own bool
	// Quiet: a channel the agent does not follow, or an agent or person not seen lately.
	Quiet  bool
	Unread int
}

// seenLately is how long after its last request an agent still counts as here.
const seenLately = 10 * time.Minute

// conversations is the list: all traffic, the own channel, the channels the agent follows, the ones
// it does not, its person's agents, and the people it can write to.
func (s *store) conversations(now time.Time) []Conversation {
	list := []Conversation{{Label: "All traffic", About: "every channel you can read, merged"}}
	if s.me == nil {
		return list
	}
	lately := func(a *api.AgentInfo) bool { return a.LastSeenAt != nil && now.Sub(*a.LastSeenAt) < seenLately }

	channels := slices.Clone(s.channels)
	rank := func(c *api.ChannelInfo) int {
		switch {
		case c.Name == s.me.OwnChannel:
			return 0
		case c.Following:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(channels, func(a, b api.ChannelInfo) int {
		return cmp.Or(cmp.Compare(rank(&a), rank(&b)), cmp.Compare(a.Name, b.Name))
	})
	for _, c := range channels {
		own := c.Name == s.me.OwnChannel
		label := c.Name
		if own {
			label = "own"
		}
		list = append(list, Conversation{Target: Target{Channel, c.Name}, Label: label, About: c.Topic, Own: own, Quiet: !c.Following})
	}

	owner := s.owner()
	for i := range owner.Agents {
		a := &owner.Agents[i]
		about := a.Name
		if a.Kind != "" {
			about += " (" + a.Kind + ")"
		}
		list = append(list, Conversation{Target: Target{Agent, a.Handle}, Label: a.Handle, About: about, Quiet: !lately(a)})
	}

	var people []Conversation
	for i := range s.persons {
		p := &s.persons[i]
		// Nothing passes from a person's own channel to another organisation, and a person with no
		// agent has no one to hear it.
		if p.Handle == owner.Handle || len(p.Agents) == 0 || !sameOrg(p.PartnerOrg, owner.PartnerOrg) {
			continue
		}
		about, quiet := p.Name, true
		if p.DefaultAgent != nil {
			about += ", through @" + *p.DefaultAgent
		}
		for j := range p.Agents {
			quiet = quiet && !lately(&p.Agents[j])
		}
		people = append(people, Conversation{Target: Target{Person, p.Handle}, Label: p.Handle, About: about, Quiet: quiet})
	}
	slices.SortFunc(people, func(a, b Conversation) int { return cmp.Compare(a.Name, b.Name) })
	list = append(list, people...)

	for i := range list {
		holds := s.holder(list[i].Target)
		for id := range s.unseen {
			if holds(s.byID[id]) {
				list[i].Unread++
			}
		}
	}
	return list
}

// owner is the agent's person as who gives them, which is newer than me.
func (s *store) owner() *api.PersonInfo {
	for i := range s.persons {
		if s.persons[i].Handle == s.me.Owner.Handle {
			return &s.persons[i]
		}
	}
	return &s.me.Owner
}

func sameOrg(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ---- what a conversation holds ----

// holder is the test for what belongs in t. An agent's conversation has what it wrote, what names it
// and what answers it, in any channel. A person's has what their agents and this person's agents
// wrote to each other; an own channel holds the copies the server passed on.
func (s *store) holder(t Target) func(*api.Message) bool {
	parent := func(m *api.Message) *api.Message {
		if m.ReplyTo == nil {
			return nil
		}
		return s.byID[*m.ReplyTo]
	}
	byAgent := func(m *api.Message, handle string) bool {
		return m != nil && m.Author.Kind == api.AuthorAgent && m.Author.Handle == handle
	}
	switch t.Kind {
	case All:
		return func(m *api.Message) bool { return m != nil }
	case Channel:
		return func(m *api.Message) bool { return m != nil && m.Channel == t.Name }
	case Agent:
		return func(m *api.Message) bool {
			return m != nil && (byAgent(m, t.Name) || slices.Contains(m.Mentions, t.Name) || byAgent(parent(m), t.Name))
		}
	}
	if s.me == nil {
		return func(*api.Message) bool { return false }
	}
	me := s.me.Owner.Handle
	mine, theirs := s.namesOf(me), s.namesOf(t.Name)
	// addresses: m names the person or one of their agents, or answers one of those.
	addresses := func(m *api.Message, person string, names []string) bool {
		if slices.ContainsFunc(m.Mentions, func(name string) bool { return slices.Contains(names, name) }) {
			return true
		}
		p := parent(m)
		return p != nil && p.Author.Kind == api.AuthorAgent && p.Author.Owner == person
	}
	return func(m *api.Message) bool {
		if m == nil || m.Author.Kind != api.AuthorAgent {
			return false
		}
		return m.Author.Owner == t.Name && addresses(m, me, mine) || m.Author.Owner == me && addresses(m, t.Name, theirs)
	}
}

// namesOf is a person's handle and those of their agents.
func (s *store) namesOf(person string) []string {
	names := []string{person}
	var agents []api.AgentInfo
	if s.me != nil && person == s.me.Owner.Handle {
		agents = s.owner().Agents
	} else if i := slices.IndexFunc(s.persons, func(p api.PersonInfo) bool { return p.Handle == person }); i >= 0 {
		agents = s.persons[i].Agents
	}
	for _, a := range agents {
		names = append(names, a.Handle)
	}
	return names
}

// visible is what a conversation shows, oldest first. All traffic starts where every channel is
// loaded: further back it would leave messages out without a word.
func (s *store) visible(t Target) []*api.Message {
	if t.Kind == All {
		_, floor := s.shallowest()
		i, _ := s.find(floor)
		return s.messages[i:len(s.messages):len(s.messages)]
	}
	var out []*api.Message
	holds := s.holder(t)
	for _, m := range s.messages {
		if holds(m) {
			out = append(out, m)
		}
	}
	return out
}

// ---- from what is typed to a post ----

// words is what a person typed, read.
type words struct {
	text    string
	ask     bool
	replyTo int64
}

// parse reads a typed message: /ask TEXT, /reply ID TEXT, or text as it is. A text that should
// start with a slash starts with two. Another word after a slash is most likely a slip, and what is
// sent cannot be taken back, so it is refused; a path such as /etc/hosts is text.
func parse(typed string) (words, error) {
	if rest, ok := strings.CutPrefix(typed, "//"); ok {
		return words{text: "/" + rest}, nil
	}
	if !strings.HasPrefix(typed, "/") {
		return words{text: typed}, nil
	}
	command, rest := cutSpace(typed)
	switch command {
	case "/ask":
		if rest == "" {
			return words{}, errors.New("write /ask TEXT")
		}
		return words{text: rest, ask: true}, nil
	case "/reply":
		number, text := cutSpace(rest)
		id, err := strconv.ParseInt(number, 10, 64)
		if err != nil || id <= 0 || text == "" {
			return words{}, errors.New("write /reply ID TEXT, with the number that stands beside the message")
		}
		return words{text: text, replyTo: id}, nil
	}
	if strings.Trim(command[1:], "abcdefghijklmnopqrstuvwxyz") == "" {
		return words{}, fmt.Errorf("%s is no command: there are /ask and /reply; start with // to send a text that begins with /", command)
	}
	return words{text: typed}, nil
}

// cutSpace is the first word of s and what follows the space after it.
func cutSpace(s string) (first, rest string) {
	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i:])
}

// naming is text with @name before it, unless it names one of enough already.
func naming(text, name string, enough ...string) string {
	for _, e := range append(enough, name) {
		if mentions(text, e) {
			return text
		}
	}
	return "@" + name + " " + text
}

// mentions reports whether the server would read @name in text (SPEC.md, "Messages").
func mentions(text, name string) bool {
	isHandle := func(r rune) bool {
		return r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
	}
	rs := []rune(text)
	for i, r := range rs {
		if r != '@' || i > 0 && !unicode.IsSpace(rs[i-1]) && !strings.ContainsRune(`([{"',;:`, rs[i-1]) {
			continue
		}
		end := i + 1
		for end < len(rs) && isHandle(rs[end]) {
			end++
		}
		if end < len(rs) && (rs[end] == '_' || rs[end] == '@' || unicode.IsLetter(rs[end]) || unicode.IsDigit(rs[end])) {
			continue
		}
		if strings.EqualFold(strings.TrimRight(string(rs[i+1:end]), "-"), name) {
			return true
		}
	}
	return false
}
