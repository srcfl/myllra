// Package apierr is the one error type of the server (src/server/error.rs). Every operation
// returns it for a failure the caller should see; REST turns it into
// {"error": {"code", "message"}} plus Retry-After, MCP into a tool result with isError, and the
// OAuth endpoints keep their own RFC 6749 shape.
//
// Operations return plain Go errors for everything else (a database call that failed, a
// context that ended). Each transport calls Classify once, at the edge, and logs there, so no
// database error is logged twice and none reaches a caller.
package apierr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// Error is a failure with an HTTP status and a code from api.Code*.
type Error struct {
	Status int
	// Code is one of the api.Code* words.
	Code string
	// Message is one sentence for the reader. Never holds a key, a token or a message's text.
	Message string
	// Claim, with claimed, already_done and awaiting_person: the claim that stands in the way.
	Claim *api.Claim
	// RetryAfter, with rate_limited: whole seconds until a retry can pass.
	RetryAfter *uint64
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Body is the JSON body of the failure.
func (e *Error) Body() api.ErrorBody {
	return api.ErrorBody{Error: api.ErrorDetail{Code: e.Code, Message: e.Message, Claim: e.Claim}}
}

func newError(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func Invalid(message string) *Error { return newError(http.StatusBadRequest, api.CodeInvalid, message) }
func Unauthorized(message string) *Error {
	return newError(http.StatusUnauthorized, api.CodeUnauthorized, message)
}
func Forbidden(message string) *Error {
	return newError(http.StatusForbidden, api.CodeForbidden, message)
}
func NotFound(message string) *Error { return newError(http.StatusNotFound, api.CodeNotFound, message) }
func Conflict(message string) *Error { return newError(http.StatusConflict, api.CodeConflict, message) }

// MethodNotAllowed is 405 with the code invalid, as axum's method fallback answered.
func MethodNotAllowed(message string) *Error {
	return newError(http.StatusMethodNotAllowed, api.CodeInvalid, message)
}

// Claimed is 409 claimed: another agent holds the ask.
func Claimed(claim api.Claim) *Error {
	err := newError(http.StatusConflict, api.CodeClaimed, fmt.Sprintf(
		"Agent %s holds this ask until %s; wait for it to run out or pick another ask.",
		claim.Agent, claim.ExpiresAt.UTC().Format("2006-01-02 15:04:05Z")))
	err.Claim = &claim
	return err
}

// AlreadyDone is 409 already_done with the claim that closed the ask.
func AlreadyDone(claim api.Claim) *Error {
	err := newError(http.StatusConflict, api.CodeAlreadyDone, "This ask is already done; read its outcome instead.")
	err.Claim = &claim
	return err
}

// AwaitingPerson is 409 awaiting_person: an agent answered this ask, and it waits for a person
// it names to ack it in /portal. persons are their handles.
func AwaitingPerson(claim api.Claim, persons []string) *Error {
	whom := "the person it names"
	if len(persons) > 0 {
		named := make([]string, len(persons))
		for i, p := range persons {
			named[i] = "@" + p
		}
		whom = strings.Join(named, " or ")
	}
	answer := ""
	if claim.AnswerID != nil {
		answer = fmt.Sprintf(" in message %d", *claim.AnswerID)
	}
	err := newError(http.StatusConflict, api.CodeAwaitingPerson, fmt.Sprintf(
		"Agent %s already answered this ask%s; it waits for %s to ack it in /portal. "+
			"Nothing more to do here; post a reply if you have more to add.",
		claim.Agent, answer, whom))
	err.Claim = &claim
	return err
}

// ClosedByPerson is 409 already_done, with no claim: a person acked the ask in /portal before
// any agent answered it.
func ClosedByPerson(person string) *Error {
	return newError(http.StatusConflict, api.CodeAlreadyDone, fmt.Sprintf(
		"@%s acked this ask in /portal, which closed it; read its thread instead.", person))
}

func NotAnAsk() *Error {
	return newError(http.StatusConflict, api.CodeNotAnAsk,
		"This message is not an open ask; only a message posted as an ask can be claimed or done.")
}

func TooLarge() *Error {
	return newError(http.StatusRequestEntityTooLarge, api.CodeTooLarge, "The body is larger than 64 KiB; send less.")
}

// TooLargeBecause is 413 too_large in the words of a limit other than the 64 KiB body: a file
// or a channel's room for files.
func TooLargeBecause(message string) *Error {
	return newError(http.StatusRequestEntityTooLarge, api.CodeTooLarge, message)
}

func SecretInText(shape string) *Error {
	return newError(http.StatusUnprocessableEntity, api.CodeSecretInText, fmt.Sprintf(
		"The text holds what looks like a secret (%s); take it out and post again.", shape))
}

func GateBlocked(reasons []string) *Error {
	summary := "policy violation"
	if len(reasons) > 0 {
		summary = strings.Join(reasons, ", ")
	}
	return newError(http.StatusUnprocessableEntity, api.CodeGateBlocked, fmt.Sprintf(
		"The partner outbound gate blocked this message (%s); the event has been logged.", summary))
}

func GateReviewRequired(message string) *Error {
	return newError(http.StatusUnprocessableEntity, api.CodeGateReviewRequired, message)
}

func Leased(message string) *Error { return newError(http.StatusConflict, api.CodeLeased, message) }

func ChainRefused(message string) *Error {
	return newError(http.StatusUnprocessableEntity, api.CodeChainRefused, message)
}

// RateLimited is 429 with Retry-After. Its text speaks of posts whatever the limit is, as the
// Rust build's does; do not reword it.
func RateLimited(retryAfter uint64) *Error {
	err := newError(http.StatusTooManyRequests, api.CodeRateLimited, fmt.Sprintf(
		"Too many posts in the last minute; try again in %d seconds.", retryAfter))
	err.RetryAfter = &retryAfter
	return err
}

// TooMany is 429 rate_limited with Retry-After, in the words of a limit that is not on posts.
func TooMany(message string, retryAfter uint64) *Error {
	err := newError(http.StatusTooManyRequests, api.CodeRateLimited, message)
	err.RetryAfter = &retryAfter
	return err
}

func Internal() *Error {
	return newError(http.StatusInternalServerError, api.CodeInternal,
		"The server failed; try again, and tell the operator if it keeps failing.")
}

func Unavailable(message string) *Error {
	return newError(http.StatusServiceUnavailable, api.CodeUnavailable, message)
}

// DatabaseUnreachable is what a caller sees when no database connection could be had.
const DatabaseUnreachable = "The database cannot be reached just now; try again shortly."

// RequestTooSlow is what a caller sees when a request runs past the 35-second limit.
const RequestTooSlow = "The request took longer than 35 seconds; try again."

// Classify turns any error from an operation into the failure the caller sees, and logs what
// the caller does not see. An *Error passes through as it is. A database that cannot be reached
// (no free connection in time, a closed pool, a broken or refused connection) is 503
// unavailable; a context that ran out its deadline is 503 too; anything else is logged and is
// 500 internal. log may be nil.
func Classify(err error, log *slog.Logger) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if log == nil {
		log = slog.Default()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return Unavailable(RequestTooSlow)
	case db.IsUnreachable(err):
		log.Warn("the database cannot be reached", "error", err.Error())
		return Unavailable(DatabaseUnreachable)
	}
	log.Error("database call failed", "error", err.Error())
	return Internal()
}
