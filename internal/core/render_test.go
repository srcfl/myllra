package core

import (
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

func msgPtr[T any](v T) *T { return &v }

// A row of MESSAGE_SELECT renders as render.rs's MessageRow::into_message did: the agent
// author with its partner org, the claim as it stands, the mentions in text order, hop and
// relayed_from on the wire only when they say something, and times in UTC.
func TestMessageRowRendersAsTheRustBuild(t *testing.T) {
	cet := time.FixedZone("CET", 3600)
	r := messageRow{
		id:                 42,
		channel:            "ops",
		agentHandle:        msgPtr("bob-a"),
		agentName:          msgPtr("Bob <A>"),
		agentOwner:         msgPtr("bob"),
		agentPartnerOrg:    msgPtr("acme"),
		session:            "lab",
		text:               "@printer and @ann, & @bob-a",
		replyTo:            msgPtr(int64(7)),
		ask:                true,
		createdAt:          time.Date(2026, 12, 3, 11, 4, 5, 120000000, cet),
		parentAsk:          msgPtr(int64(40)),
		hop:                2,
		mentionHandles:     []string{"bob-a", "ann", "printer"},
		claimMessageID:     msgPtr(int64(42)),
		claimAgent:         msgPtr("cid-a"),
		claimOwner:         msgPtr("cid"),
		claimSession:       msgPtr("default"),
		claimState:         "awaiting_person",
		claimedAt:          msgPtr(time.Date(2026, 12, 3, 11, 5, 0, 0, cet)),
		expiresAt:          msgPtr(time.Date(2026, 12, 3, 11, 15, 0, 0, cet)),
		answeredAt:         msgPtr(time.Date(2026, 12, 3, 11, 6, 0, 500, cet)),
		answerID:           msgPtr(int64(43)),
		awaitingPerson:     []string{"ann"},
		relayedFrom:        msgPtr(int64(41)),
		relayedFromChannel: msgPtr("own-ann"),
	}
	got := string(jsonx.MustMarshal(r.message()))
	want := `{"id":42,"channel":"ops",` +
		`"author":{"kind":"agent","handle":"bob-a","name":"Bob <A>","owner":"bob","session":"lab","partner_org":"acme"},` +
		`"text":"@printer and @ann, & @bob-a","reply_to":7,"ask":true,"mentions":["printer","ann","bob-a"],` +
		`"created_at":"2026-12-03T10:04:05.120Z","redacted":false,` +
		`"claim":{"message_id":42,"agent":"cid-a","owner":"cid","session":"default","state":"awaiting_person",` +
		`"claimed_at":"2026-12-03T10:05:00Z","expires_at":"2026-12-03T10:15:00Z","done_at":null,"outcome_id":null,` +
		`"answered_at":"2026-12-03T10:06:00.000000500Z","answer_id":43},` +
		`"parent_ask":40,"hop":2,"awaiting_person":["ann"],"relayed_from":{"channel":"own-ann","message_id":41}}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// A hook's message, redacted, unclaimed, starting no chain: the wire leaves out what is empty,
// and a redacted message names no one, whatever the row still lists.
func TestAHookRowRendersWithoutTheOptionalFields(t *testing.T) {
	r := messageRow{
		id:             9,
		channel:        "alarms",
		hookName:       msgPtr("grafana"),
		hookOwner:      msgPtr("ann"),
		createdAt:      time.Date(2026, 12, 3, 10, 4, 5, 0, time.UTC),
		redacted:       true,
		mentionHandles: []string{"bob-a"},
		claimState:     "held",
		awaitingPerson: []string{},
	}
	got := string(jsonx.MustMarshal(r.message()))
	want := `{"id":9,"channel":"alarms","author":{"kind":"hook","name":"grafana","owner":"ann"},"text":"",` +
		`"reply_to":null,"ask":false,"mentions":[],"created_at":"2026-12-03T10:04:05Z","redacted":true,"claim":null}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// A claim renders only with its message id and both times; relayed_from only with both halves.
func TestHalfAClaimOrHalfARelayIsNone(t *testing.T) {
	r := messageRow{
		agentHandle:    msgPtr("a"),
		claimMessageID: msgPtr(int64(1)),
		claimedAt:      msgPtr(time.Now()),
		relayedFrom:    msgPtr(int64(3)),
	}
	m := r.message()
	if m.Claim != nil || m.RelayedFrom != nil {
		t.Fatalf("%+v %+v", m.Claim, m.RelayedFrom)
	}
	if m.Author.Kind != api.AuthorAgent || m.Author.Name != "" || m.Author.Owner != "" {
		t.Fatalf("%+v", m.Author)
	}
}

func TestHopOf(t *testing.T) {
	for in, want := range map[int16]uint8{0: 0, 1: 1, 4: 4, 255: 255, 256: 255, -1: 255} {
		if got := hopOf(in); got != want {
			t.Errorf("hopOf(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestClaimStateOf(t *testing.T) {
	for in, want := range map[string]api.ClaimState{
		"done": api.ClaimDone, "awaiting_person": api.ClaimAwaitingPerson, "expired": api.ClaimExpired,
		"held": api.ClaimHeld, "odd": api.ClaimHeld,
	} {
		if got := claimStateOf(in); got != want {
			t.Errorf("claimStateOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKindOf(t *testing.T) {
	for in, want := range map[string]api.ChannelKind{
		"own": api.ChannelOwn, "partner": api.ChannelPartner, "team": api.ChannelTeam, "odd": api.ChannelTeam,
	} {
		if got := KindOf(in); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMessageMetaIsOpenToClaims(t *testing.T) {
	for _, tc := range []struct {
		m    MessageMeta
		want bool
	}{
		{MessageMeta{Ask: true}, true},
		{MessageMeta{Ask: true, Redacted: true}, false},
		{MessageMeta{}, false},
	} {
		if got := tc.m.IsOpenToClaims(); got != tc.want {
			t.Errorf("%+v: %v", tc.m, got)
		}
	}
}

// Neither a NewMessage nor a row of the message select shows its text when logged.
func TestTextStaysOutOfLogs(t *testing.T) {
	msg := NewMessage{Text: "the code is 4711"}
	row := &messageRow{id: 3, text: "the code is 4711"}
	for _, s := range []string{msg.String(), (&msg).String(), msg.LogValue().String(), row.String()} {
		if strings.Contains(s, "4711") {
			t.Fatal(s)
		}
	}
}

// A message that names an agent by a handle it gave up names it by its handle now, once; a
// name that is still a handle or a skill of its own stays as it is.
func TestMentionsAreShownByTheHandleTheyHaveNow(t *testing.T) {
	for _, c := range []struct {
		text             string
		handles, renamed []string
		want             string
	}{
		{"@ann and @bob-a", []string{"bob-a", "ann"}, nil, "ann,bob-a"},
		{"@bob-old, then @ann", []string{"bob-a", "ann"}, []string{"bob-old bob-a"}, "bob-a,ann"},
		{"@bob-old and @bob-a", []string{"bob-a"}, []string{"bob-old bob-a", "bob-older bob-a"}, "bob-a"},
		{"@printer", []string{"printer", "bob-a"}, []string{"printer bob-a"}, "printer"},
		{"", []string{"bob-a"}, []string{"bob-old bob-a"}, ""},
	} {
		if got := strings.Join(mentionsNow(c.text, c.handles, c.renamed), ","); got != c.want {
			t.Errorf("%q %v %v: got %q, want %q", c.text, c.handles, c.renamed, got, c.want)
		}
	}
}
