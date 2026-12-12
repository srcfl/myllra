package core

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// Tests of the delivery unit that need no database.

func TestDeliveryWhyKeepsTheAPIOrder(t *testing.T) {
	all := hit{own: true, mention: true, skill: true, follow: true, reply: true}
	if got := all.why(); !slices.Equal(got, []api.Why{api.WhyOwn, api.WhyMention, api.WhySkill, api.WhyFollow, api.WhyReply}) {
		t.Errorf("why %v", got)
	}
	if got := (hit{follow: true, mention: true}).why(); !slices.Equal(got, []api.Why{api.WhyMention, api.WhyFollow}) {
		t.Errorf("why %v", got)
	}
}

// outgoing.rs tests::only_an_open_ask_meant_for_the_agent_wakes_it, its SQL half: the interval in
// the SQL is the one the API names.
func TestDeliveryUnansweredUsesTheAPIsInterval(t *testing.T) {
	if want := fmt.Sprintf("interval '%d seconds'", api.UnansweredAfterSeconds); !strings.Contains(UnansweredSQL, want) {
		t.Errorf("UnansweredSQL lacks %q", want)
	}
	if !strings.Contains(UnansweredSQL, answeredSQL) {
		t.Error("UnansweredSQL does not use answeredSQL")
	}
}

func TestDeliveryAADsBindAgentAndSession(t *testing.T) {
	if got := string(webhookSecretAAD(7, "build")); got != "webhook:7:build" {
		t.Errorf("secret AAD %q", got)
	}
	if got := string(webhookAuthorizationAAD(7, "build")); got != "webhook-auth:7:build" {
		t.Errorf("authorization AAD %q", got)
	}
}

// What http's HeaderValue::from_str takes: tab and visible ASCII, and any byte above 0x7f.
func TestDeliveryHeaderValues(t *testing.T) {
	for _, ok := range []string{"Bearer abc", "a\tb", "Bearer åäö", "~!@#$%^&*()"} {
		if !validHeaderValue(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"a\nb", "a\rb", "a\x00b", "a\x7fb", "a\x1fb"} {
		if validHeaderValue(bad) {
			t.Errorf("%q taken", bad)
		}
	}
}

func TestDeliveryLeasedWebhookHidesItsSecrets(t *testing.T) {
	h := &LeasedWebhook{ID: 3, Agent: "a", Session: "s", URL: "https://example.com/in?token=abc", secret: "myllra_wh_x"}
	for _, shown := range []string{h.String(), h.LogValue().String(), fmt.Sprint(h), fmt.Sprintf("%v", h)} {
		if strings.Contains(shown, "abc") || strings.Contains(shown, "example") || strings.Contains(shown, "myllra_wh") {
			t.Errorf("shows %q", shown)
		}
	}
}

// ---- holding --------------------------------------------------------------------------------

// dlvHold runs one hold in the background and gives what it ended with.
func dlvHold(ctx context.Context, s *Service, seen int64, deadline time.Time) <-chan holdEnd {
	w := s.subscribe()
	done := make(chan holdEnd, 1)
	go func() { done <- w.hold(ctx, seen, deadline) }()
	return done
}

func dlvWantHeld(t *testing.T, done <-chan holdEnd) {
	t.Helper()
	select {
	case got := <-done:
		t.Fatalf("the hold ended with %d", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func dlvWantEnd(t *testing.T, done <-chan holdEnd, want holdEnd) {
	t.Helper()
	select {
	case got := <-done:
		if got != want {
			t.Fatalf("the hold ended with %d, want %d", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the hold did not end")
	}
}

func TestDeliveryAWakeUpAtOrBelowTheCursorIsNotForTheHolder(t *testing.T) {
	s := &Service{Deps: Deps{Hub: db.NewHub()}}
	done := dlvHold(context.Background(), s, 10, time.Now().Add(time.Minute))
	dlvWantHeld(t, done)
	s.Hub.Bump(9)
	dlvWantHeld(t, done)
	s.Hub.Bump(10)
	dlvWantHeld(t, done)
	s.Hub.Bump(11)
	dlvWantEnd(t, done, holdLookAgain)
}

func TestDeliveryALostListenConnectionAlwaysWakes(t *testing.T) {
	s := &Service{Deps: Deps{Hub: db.NewHub()}}
	done := dlvHold(context.Background(), s, 10, time.Time{})
	dlvWantHeld(t, done)
	s.Hub.Bump(math.MaxInt64)
	dlvWantEnd(t, done, holdLookAgain)
}

// A message that lands between the wakeSubscription and the hold still wakes it: subscribe first,
// then look, then hold.
func TestDeliveryAWakeUpBeforeTheHoldIsNotLost(t *testing.T) {
	s := &Service{Deps: Deps{Hub: db.NewHub()}}
	w := s.subscribe()
	s.Hub.Bump(11)
	if got := w.hold(context.Background(), 10, time.Now().Add(time.Minute)); got != holdLookAgain {
		t.Fatalf("ended with %d", got)
	}
}

func TestDeliveryTheDeadlineEndsTheHold(t *testing.T) {
	s := &Service{Deps: Deps{Hub: db.NewHub()}}
	start := time.Now()
	dlvWantEnd(t, dlvHold(context.Background(), s, 0, start.Add(100*time.Millisecond)), holdLookAgain)
	if since := time.Since(start); since < 100*time.Millisecond {
		t.Errorf("ended after %v", since)
	}
	// The look after the timer finds nothing; the next hold sees the deadline has passed.
	dlvWantEnd(t, dlvHold(context.Background(), s, 0, start.Add(100*time.Millisecond)), holdTimeUp)
}

func TestDeliveryStoppingAndAGoneCallerEndTheHold(t *testing.T) {
	s := &Service{Deps: Deps{Hub: db.NewHub()}}
	ctx, cancel := context.WithCancel(context.Background())
	done := dlvHold(ctx, s, 0, time.Time{})
	dlvWantHeld(t, done)
	cancel()
	dlvWantEnd(t, done, holdStopped)

	done = dlvHold(context.Background(), s, 0, time.Now().Add(time.Minute))
	dlvWantHeld(t, done)
	s.Hub.Stop()
	dlvWantEnd(t, done, holdStopped)
	// Once stopping, a hold ends at once.
	dlvWantEnd(t, dlvHold(context.Background(), s, 0, time.Time{}), holdStopped)
}

func TestDeliveryOldNotificationsDoNotPostponeTheRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{Deps: Deps{Hub: db.NewHub()}}
		start := time.Now()
		done := dlvHold(t.Context(), s, 10, time.Time{})
		for range 2 {
			time.Sleep(10 * time.Second)
			s.Hub.Bump(10)
		}
		if end := <-done; end != holdLookAgain || time.Since(start) != RecheckEvery {
			t.Fatalf("hold ended with %d after %s, want a recheck after %s", end, time.Since(start), RecheckEvery)
		}
	})
}
