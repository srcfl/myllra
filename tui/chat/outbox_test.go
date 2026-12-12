package chat

import (
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
)

func TestTakeBackDoesNotRemoveANewerFailure(t *testing.T) {
	c := New(nil, Options{})
	c.outbox = []*Pending{
		{ClientID: "first", To: general, Problem: "failed"},
		{ClientID: "second", To: own, Problem: "failed"},
		{ClientID: "sending", To: own},
	}
	if p, ok := c.TakeBackID("first"); !ok || p.To != general {
		t.Fatal("took back the wrong post")
	}
	for _, id := range []string{"", "first", "sending"} {
		if _, ok := c.TakeBackID(id); ok {
			t.Fatalf("took back %q", id)
		}
	}
	if st := c.State(); st.Failed != 1 || st.Sending != 1 {
		t.Fatal("other posts were affected")
	}
}

func TestSendChecksBytesAfterAddingTheRecipient(t *testing.T) {
	c := New(nil, Options{})
	c.store.me = &api.Me{OwnChannel: "own-alice"}
	full := strings.Repeat("å", api.MaxTextBytes/2)
	if err := c.Send(general, full); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(Target{Agent, "alice-codex"}, full); err == nil {
		t.Fatal("ignored the added mention")
	}
	if err := c.Reply(general, 42, full+"!"); err == nil {
		t.Fatal("accepted a long reply")
	}
	if len(c.outbox) != 1 {
		t.Fatal("long text was queued")
	}
}
