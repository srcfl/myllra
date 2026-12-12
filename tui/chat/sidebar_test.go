package chat

import (
	"fmt"
	"slices"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/tui/chattest"
)

// State is called on each new message and must coexist with keyboard input.
func BenchmarkSidebarState(b *testing.B) {
	for _, unread := range []int{0, 500, 5000} {
		b.Run(fmt.Sprint(unread), func(b *testing.B) {
			c := New(nil, Options{})
			c.store.me = &api.Me{Owner: api.PersonInfo{Handle: "alice", Agents: []api.AgentInfo{{Handle: "alice-codex"}}}}
			var channels []api.ChannelInfo
			for i := range 100 {
				name := fmt.Sprintf("user-%d", i)
				c.store.persons = append(c.store.persons, api.PersonInfo{Handle: name, Agents: []api.AgentInfo{{Handle: name + "-agent"}}})
				channels = append(channels, api.ChannelInfo{Name: fmt.Sprintf("channel-%d", i)})
			}
			c.store.setChannels(channels)
			for i := range unread {
				a := chattest.Agent("alice-codex")
				name := c.store.persons[i%100].Handle
				msg := chattest.Message(int64(i+1), channels[i%100].Name, a, chattest.Noon, "@"+name+" hello")
				msg.Mentions = []string{name}
				c.store.add([]api.Message{msg})
			}
			for b.Loop() {
				c.State()
			}
		})
	}
}

// A post can reach the same row through its author, mentions and reply
// target. Count it once there, even when it also belongs to other rows.
func TestUnreadMatchesOverlappingConversations(t *testing.T) {
	c := New(nil, Options{})
	person := func(handle string, agents ...string) api.PersonInfo {
		p := api.PersonInfo{Handle: handle}
		for _, a := range agents {
			p.Agents = append(p.Agents, api.AgentInfo{Handle: a})
		}
		return p
	}
	c.store.me = &api.Me{Owner: person("alice", "alice-older")}
	c.store.persons = []api.PersonInfo{
		person("alice", "alice-codex", "alice-claude"),
		person("bob", "bob-claude", "bob-codex"),
		person("carol", "carol-bot"),
	}
	c.store.setChannels([]api.ChannelInfo{{Name: "general"}, {Name: "bob"}})
	add := func(id int64, author api.Author, channel, text string, reply int64) {
		msg := chattest.Message(id, channel, author, chattest.Noon, text)
		if reply != 0 {
			msg.ReplyTo = &reply
		}
		c.store.add([]api.Message{msg})
	}
	alice, bob := chattest.Agent("alice-codex"), chattest.Agent("bob-claude")
	add(1, alice, "general", "@bob @bob-claude @bob-codex @alice-codex", 0)
	add(2, bob, "general", "@alice @alice-codex @alice-claude", 1)
	add(3, alice, "general", "@bob @carol-bot", 2)
	add(4, chattest.Agent("carol-bot"), "general", "reply only", 3)
	add(5, bob, "bob", "@carol @unrelated", 0)
	add(6, api.Author{Kind: api.AuthorHook, Owner: "bob"}, "bob", "@alice @alice-claude", 0)
	add(7, bob, "bob", "@alice-older", 0)
	add(8, alice, "bob", "@alice-codex", 5)
	add(9, bob, "general", "parent not loaded", 99)
	check := func(want map[Target][]int64) {
		t.Helper()
		list := c.State().Conversations
		if len(list) != len(want) {
			t.Fatalf("got %d rows, want %d", len(list), len(want))
		}
		for _, row := range list {
			var unseen []int64
			for _, msg := range c.Messages(row.Target).Messages {
				if c.store.unseen[msg.ID] {
					unseen = append(unseen, msg.ID)
				}
			}
			if !slices.Equal(unseen, want[row.Target]) || row.Unread != len(unseen) {
				t.Errorf("%v shows %v with count %d, want %v", row.Target, unseen, row.Unread, want[row.Target])
			}
		}
	}
	check(map[Target][]int64{
		{}: {1, 2, 3, 4, 5, 6, 7, 8, 9}, general: {1, 2, 3, 4, 9}, {Channel, "bob"}: {5, 6, 7, 8},
		{Agent, "alice-codex"}: {1, 2, 3, 4, 8}, {Agent, "alice-claude"}: {2, 6},
		{Person, "bob"}: {1, 2, 3, 8}, {Person, "carol"}: {3, 4},
	})
	c.Seen(Target{Person, "bob"}, 8)
	check(map[Target][]int64{
		{}: {4, 5, 6, 7, 9}, general: {4, 9}, {Channel, "bob"}: {5, 6, 7},
		{Agent, "alice-codex"}: {4}, {Agent, "alice-claude"}: {6},
		{Person, "bob"}: nil, {Person, "carol"}: {4},
	})
}
