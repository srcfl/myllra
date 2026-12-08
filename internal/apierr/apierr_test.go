package apierr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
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

// error.rs tests::an_unreachable_database_is_503: sqlx's PoolTimedOut, PoolClosed, Io and
// WorkerCrashed, as pgx gives them.
func TestAnUnreachableDatabaseIs503(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	_, connect := pgconn.Connect(context.Background(), "postgres://nobody@127.0.0.1:1/nothing?connect_timeout=2")
	for _, err := range []error{
		db.ErrPoolTimedOut,
		fmt.Errorf("list: %w", db.ErrPoolTimedOut),
		errors.New("closed pool"),
		refused,
		connect,
		io.ErrUnexpectedEOF,
	} {
		got := Classify(err, slog.New(slog.DiscardHandler))
		if got.Status != http.StatusServiceUnavailable || got.Code != api.CodeUnavailable || got.Message != DatabaseUnreachable {
			t.Errorf("%v: %+v", err, got)
		}
	}
	if got := Classify(context.DeadlineExceeded, nil); got.Status != http.StatusServiceUnavailable || got.Message != RequestTooSlow {
		t.Errorf("a request past its time: %+v", got)
	}
}

// error.rs tests::other_database_failures_are_500
func TestOtherDatabaseFailuresAre500(t *testing.T) {
	for _, err := range []error{pgx.ErrNoRows, errors.New("odd"), &pgconn.PgError{Code: "23505"}} {
		got := Classify(err, slog.New(slog.DiscardHandler))
		if got.Status != http.StatusInternalServerError || got.Code != api.CodeInternal {
			t.Errorf("%v: %+v", err, got)
		}
	}
}
