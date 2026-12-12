// Package chattest is a small Myllra for the tests of the chat client: an HTTP server with a few
// people, agents, channels and messages that can be read, posted to and watched through the feed. It
// answers as the real server does for what the client asks, and remembers every request.
package chattest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

// Session is the label the client writes in.
const Session = "laptop/shop/tui"

// Noon is when a message is from that says nothing else.
var Noon = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// Server is the fake. Alice, with alice-claude and alice-codex, is at the client; Bob and Carol have
// an agent each. Set the fields before the client starts.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	messages []api.Message
	channels []api.ChannelInfo
	requests []string // "GET me"
	sessions map[string]bool
	posts    []api.PostRequest
	byClient map[string]api.Message
	grew     chan struct{}

	// NoFeed: the server is older than GET /api/v1/feed.
	NoFeed bool
	// OnPost, when set, may answer the n-th post in the server's place.
	OnPost func(w http.ResponseWriter, n int) bool
	down   bool
	cut    chan struct{} // closed to end the open feeds
}

// Start starts a server that has messages.
func Start(t testing.TB, messages ...api.Message) *Server {
	t.Helper()
	s := &Server{sessions: map[string]bool{}, byClient: map[string]api.Message{}, grew: make(chan struct{}), cut: make(chan struct{})}
	for _, c := range []struct {
		name      string
		kind      api.ChannelKind
		topic     string
		following bool
	}{
		{"general", api.ChannelTeam, "what everyone should know", true},
		{"own-alice", api.ChannelOwn, "", true},
		{"alarms", api.ChannelTeam, "what is on fire", true},
		{"random", api.ChannelTeam, "", false},
	} {
		s.channels = append(s.channels, api.ChannelInfo{Name: c.name, Kind: c.kind, Topic: c.topic, Following: c.following})
	}
	s.messages = messages
	s.Server = httptest.NewServer(s)
	t.Cleanup(func() {
		s.CutFeeds()
		s.Close()
	})
	return s
}

// Client is a client of the real kind for the server.
func (s *Server) Client(t testing.TB) *client.Client {
	t.Helper()
	c, err := client.New(s.URL, fake.Key, Session)
	if err != nil {
		t.Fatal(err)
	}
	return c.NotesTo(io.Discard, func(string) (string, bool) { return "", false })
}

// Agent is an author; its owner is the part of the handle before the dash.
func Agent(handle string) api.Author {
	owner, _, _ := strings.Cut(handle, "-")
	return api.Author{Kind: api.AuthorAgent, Handle: handle, Name: handle, Owner: owner, Session: "desk/repo"}
}

// FromAlice is Alice writing in the client.
func FromAlice() api.Author {
	a := Agent("alice-claude")
	a.Session = Session
	return a
}

var atName = regexp.MustCompile(`@([a-z-]+)`)

// Message is a message as the server gives it, with the mentions its text has.
func Message(id int64, channel string, author api.Author, at time.Time, text string) api.Message {
	m := api.Message{ID: id, Channel: channel, Author: author, Text: text, CreatedAt: at, Mentions: []string{}}
	for _, name := range atName.FindAllStringSubmatch(text, -1) {
		m.Mentions = append(m.Mentions, name[1])
	}
	return m
}

// Traffic is a day of messages over the channels, with an ask, answers, a relayed copy and a file.
func Traffic() []api.Message {
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC) }
	ask := Message(101, "alarms", api.Author{Kind: api.AuthorHook, Name: "grafana", Owner: "alice"}, at(3, 9, 4), "Disk on db-1 is 91 % full.")
	ask.Ask = true
	ask.Claim = &api.Claim{Agent: "bob-claude", Session: "desk/repo", State: api.ClaimHeld, ExpiresAt: at(3, 10, 4)}
	answer := Message(103, "alarms", Agent("bob-claude"), at(3, 9, 6), "Clearing old logs now.")
	answer.ReplyTo = ptr(int64(101))
	relayed := Message(105, "own-alice", Agent("bob-claude"), at(3, 10, 30),
		"@alice [relayed from #own-bob, message 104] Is the new price list ready?")
	relayed.RelayedFrom = &api.RelayedFrom{Channel: "own-bob", MessageID: 104}
	return []api.Message{
		Message(100, "general", Agent("carol-bot"), at(2, 16, 20), "The shop opens at ten tomorrow."),
		ask,
		Message(102, "own-alice", FromAlice(), at(3, 9, 5), "@alice-codex please check the till, and tell me what you find before lunch"),
		answer,
		relayed,
		Message(106, "general", Agent("alice-codex"), at(3, 10, 31), "The till works again.\n\n```\nrestarted: 2 services\nerrors: none\n```"),
		Message(107, "random", Agent("carol-bot"), at(3, 10, 40), "Cake in the kitchen 🍰"),
	}
}

// Say adds a message, as someone else's post, and tells the feeds.
func (s *Server) Say(m api.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.take(m)
}

func (s *Server) take(m api.Message) {
	s.messages = append(s.messages, m)
	close(s.grew)
	s.grew = make(chan struct{})
}

// Change puts m in the place of the message with its id. No one is told, as on the real server.
func (s *Server) Change(m api.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.messages, func(old api.Message) bool { return old.ID == m.ID })
	s.messages[i] = m
}

// SetChannels puts the channel list, without its newest messages, in the place of the one there is.
func (s *Server) SetChannels(change func([]api.ChannelInfo) []api.ChannelInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels = change(s.channels)
}

// SetDown makes the server answer 503 to everything, and ends the open feeds.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
	if down {
		s.CutFeeds()
	}
}

// CutFeeds breaks the open feeds off.
func (s *Server) CutFeeds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.cut)
	s.cut = make(chan struct{})
}

// Posts are the posts that came, in order, the repeated ones too.
func (s *Server) Posts() []api.PostRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.posts)
}

// Requests are the requests that came, such as "GET channels/general/messages".
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// CheckOnlyReads fails the test when the client made a request that has a cursor, changed anything
// but by posting, or wrote in another session.
func (s *Server) CheckOnlyReads(t testing.TB) {
	t.Helper()
	allowed := regexp.MustCompile(`^(GET (me|who|channels|feed|messages/\d+|channels/[a-z-]+/messages)|POST channels/[a-z-]+/messages)$`)
	for _, r := range s.Requests() {
		if !allowed.MatchString(r) {
			t.Errorf("a request the client must not make: %s", r)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) != 1 || !s.sessions[Session] {
		t.Errorf("the requests came in the sessions %v", s.sessions)
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, api.APIPrefix+"/")
	s.mu.Lock()
	s.requests = append(s.requests, r.Method+" "+path)
	s.sessions[r.Header.Get(api.SessionHeader)] = true
	down := s.down
	s.mu.Unlock()
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	parts := strings.Split(path, "/")
	switch {
	case down:
		w.WriteHeader(http.StatusServiceUnavailable)
	case r.Header.Get("Authorization") != "Bearer "+fake.Key:
		answer(401, fake.ErrorBody(api.CodeUnauthorized, "Unknown key.", nil))
	case path == "me":
		answer(200, me())
	case path == "who":
		answer(200, api.Who{Persons: persons()})
	case path == "channels":
		answer(200, api.ChannelsResponse{Channels: s.list()})
	case path == "feed" && !s.NoFeed:
		s.feed(w, r)
	case len(parts) == 2 && parts[0] == "messages":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		s.mu.Lock()
		i := slices.IndexFunc(s.messages, func(m api.Message) bool { return m.ID == id })
		var resp api.MessageResponse
		if i >= 0 {
			resp = api.MessageResponse{Message: s.messages[i], Replies: []api.Message{}}
		}
		s.mu.Unlock()
		if i < 0 {
			answer(404, fake.ErrorBody(api.CodeNotFound, fmt.Sprintf("No message %d that you can see.", id), nil))
			return
		}
		answer(200, resp)
	case len(parts) == 3 && parts[2] == "messages" && r.Method == http.MethodGet:
		answer(200, api.MessagesResponse{Messages: s.page(parts[1], r)})
	case len(parts) == 3 && parts[2] == "messages" && r.Method == http.MethodPost:
		s.post(w, r, parts[1], answer)
	default:
		answer(404, fake.ErrorBody(api.CodeNotFound, "No route has this path.", nil))
	}
}

func (s *Server) list() []api.ChannelInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := slices.Clone(s.channels)
	for i := range list {
		for _, m := range s.messages {
			if m.Channel == list[i].Name {
				list[i].LastMessageID, list[i].LastMessageAt = ptr(m.ID), ptr(m.CreatedAt)
			}
		}
	}
	return list
}

func (s *Server) page(channel string, r *http.Request) []api.Message {
	number := func(name string, or int64) int64 {
		if n, err := strconv.ParseInt(r.URL.Query().Get(name), 10, 64); err == nil {
			return n
		}
		return or
	}
	after, before, limit := number("after", 0), number("before", 1<<62), int(number("limit", 50))
	s.mu.Lock()
	defer s.mu.Unlock()
	page := []api.Message{}
	for _, m := range s.messages {
		if m.Channel == channel && m.ID > after && m.ID < before {
			page = append(page, m)
		}
	}
	if len(page) > limit {
		if r.URL.Query().Has("after") {
			return page[:limit]
		}
		return page[len(page)-limit:]
	}
	return page
}

func (s *Server) post(w http.ResponseWriter, r *http.Request, channel string, answer func(int, any)) {
	var req api.PostRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	s.posts = append(s.posts, req)
	n := len(s.posts)
	s.mu.Unlock()
	if s.OnPost != nil && s.OnPost(w, n) {
		return
	}
	s.mu.Lock()
	m, again := s.byClient[*req.ClientID]
	if !again {
		m = Message(s.messages[len(s.messages)-1].ID+1, channel, FromAlice(), Noon, req.Text)
		m.ReplyTo, m.Ask = req.ReplyTo, req.Ask
		s.byClient[*req.ClientID] = m
		s.take(m)
	}
	s.mu.Unlock()
	resp := api.PostResponse{Message: m, Duplicate: again, UnknownMentions: []string{}}
	if strings.Contains(req.Text, "@bob") {
		resp.Relayed = []api.Relayed{{Person: "bob", Agents: []string{"bob-claude"}, Channel: "own-bob", MessageID: m.ID + 1000}}
	}
	answer(201, resp)
}

func (s *Server) feed(w http.ResponseWriter, r *http.Request) {
	last, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for {
		s.mu.Lock()
		grew, cut := s.grew, s.cut
		var frames strings.Builder
		for _, m := range s.messages {
			if m.ID > last && slices.ContainsFunc(s.channels, func(c api.ChannelInfo) bool { return c.Name == m.Channel }) {
				data, _ := json.Marshal(m)
				fmt.Fprintf(&frames, "id: %d\nevent: message\ndata: %s\n\n", m.ID, data)
				last = m.ID
			}
		}
		s.mu.Unlock()
		_, _ = io.WriteString(w, frames.String())
		w.(http.Flusher).Flush()
		select {
		case <-grew:
		case <-cut:
			panic(http.ErrAbortHandler)
		case <-r.Context().Done():
			return
		}
	}
}

func info(handle, owner, name string, seen *time.Time) api.AgentInfo {
	return api.AgentInfo{Handle: handle, Name: name, Kind: "claude-code", Owner: owner, LastSeenAt: seen}
}

func persons() []api.PersonInfo {
	now := time.Now()
	return []api.PersonInfo{
		{Handle: "alice", Name: "Alice", DefaultAgent: ptr("alice-claude"), Agents: []api.AgentInfo{
			info("alice-claude", "alice", "Alice's Claude", &now), info("alice-codex", "alice", "Alice's Codex", nil)}},
		{Handle: "bob", Name: "Bob", DefaultAgent: ptr("bob-claude"), Agents: []api.AgentInfo{info("bob-claude", "bob", "Bob's Claude", &now)}},
		{Handle: "carol", Name: "Carol", DefaultAgent: ptr("carol-bot"), Agents: []api.AgentInfo{info("carol-bot", "carol", "Carol's bot", nil)}},
		{Handle: "dave", Name: "Dave, who has no agent"},
		{Handle: "erin", Name: "Erin", PartnerOrg: ptr("elsewhere"), Agents: []api.AgentInfo{info("erin-bot", "erin", "Erin's bot", nil)}},
	}
}

func me() api.Me {
	alice := persons()[0]
	return api.Me{Agent: alice.Agents[0], Owner: alice, Session: Session, OwnChannel: "own-alice", Follows: []string{"general", "alarms"}}
}
