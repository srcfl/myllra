package apierr

import (
	"errors"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// error.rs tests::the_body_carries_code_message_and_claim
func TestTheBodyCarriesCodeMessageAndClaim(t *testing.T) {
	body := NotAnAsk().Body()
	if body.Error.Code != "not_an_ask" || body.Error.Claim != nil {
		t.Fatalf("%+v", body)
	}
}

func TestClaimedNamesHolderAndTime(t *testing.T) {
	c := api.Claim{Agent: "bob", ExpiresAt: time.Date(2026, 5, 6, 7, 8, 9, 500, time.UTC)}
	got := Claimed(c).Message
	want := "Agent bob holds this ask until 2026-05-06 07:08:09Z; wait for it to run out or pick another ask."
	if got != want {
		t.Fatal(got)
	}
}

func TestAwaitingPersonText(t *testing.T) {
	id := int64(42)
	got := AwaitingPerson(api.Claim{Agent: "a", AnswerID: &id}, []string{"x", "y"}).Message
	want := "Agent a already answered this ask in message 42; it waits for @x or @y to ack it in /portal. Nothing more to do here; post a reply if you have more to add."
	if got != want {
		t.Fatal(got)
	}
}

func TestClassifyPassesErrorsThrough(t *testing.T) {
	e := Forbidden("no")
	if Classify(e, nil) != e {
		t.Fatal("an *Error passes through")
	}
	wrapped := errors.Join(errors.New("ctx"), e)
	if Classify(wrapped, nil) != e {
		t.Fatal("a wrapped *Error passes through")
	}
	if Classify(errors.New("boom"), nil).Status != 500 {
		t.Fatal("anything else is 500")
	}
}
