package core

// Rows into the wire's Message and Claim (ops/render.rs). Every query that returns messages
// starts with MessageSelect and is read here, so a message looks the same whichever route
// returns it.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/mentions"
)

// messageRow is a row of MessageSelect, column by column. It holds a message's text, so it is
// never logged.
type messageRow struct {
	id                 int64
	channel            string
	agentHandle        *string
	agentName          *string
	agentOwner         *string
	agentPartnerOrg    *string
	session            string
	hookName           *string
	hookOwner          *string
	text               string
	replyTo            *int64
	ask                bool
	createdAt          time.Time
	redacted           bool
	untrustedExternal  bool
	parentAsk          *int64
	hop                int16
	mentionHandles     []string
	mentionRenamed     []string
	claimMessageID     *int64
	claimAgent         *string
	claimOwner         *string
	claimSession       *string
	claimHook          *string
	claimState         string
	claimedAt          *time.Time
	expiresAt          *time.Time
	doneAt             *time.Time
	outcomeID          *int64
	answeredAt         *time.Time
	answerID           *int64
	awaitingPerson     []string
	ackedBy            *string
	relayedFrom        *int64
	relayedFromChannel *string
	attachments        []byte
}

func (r *messageRow) String() string { return fmt.Sprintf("messageRow(%d, [text hidden])", r.id) }

// columns gives pgx the destinations for MessageSelect, once per result set.
func (r *messageRow) columns() []any {
	return []any{
		&r.id, &r.channel,
		&r.agentHandle, &r.agentName, &r.agentOwner,
		&r.agentPartnerOrg, &r.session,
		&r.hookName, &r.hookOwner,
		&r.text, &r.replyTo, &r.ask, &r.createdAt, &r.redacted,
		&r.untrustedExternal, &r.parentAsk, &r.hop,
		&r.mentionHandles,
		&r.mentionRenamed,
		&r.claimMessageID, &r.claimAgent, &r.claimOwner,
		&r.claimSession, &r.claimHook,
		&r.claimState,
		&r.claimedAt, &r.expiresAt, &r.doneAt, &r.outcomeID, &r.answeredAt, &r.answerID,
		&r.awaitingPerson,
		&r.ackedBy,
		&r.relayedFrom, &r.relayedFromChannel,
		&r.attachments,
	}
}

// message is the row as the wire has it.
func (r *messageRow) message() api.Message {
	m := api.Message{
		ID:      r.id,
		Channel: r.channel,
		Text:    r.text,
		ReplyTo: r.replyTo,
		Ask:     r.ask,
		// The database keeps mentions as two id lists and a list of skills; the text gives their
		// order, and a name that is both a handle and a skill comes once.
		Mentions:          mentionsNow(r.text, r.mentionHandles, r.mentionRenamed),
		CreatedAt:         r.createdAt.UTC(),
		Redacted:          r.redacted,
		UntrustedExternal: r.untrustedExternal,
		ParentAsk:         r.parentAsk,
		Hop:               hopOf(r.hop),
		AwaitingPerson:    r.awaitingPerson,
		AckedBy:           r.ackedBy,
		Attachments:       attachmentRefs(r.attachments),
	}
	if r.agentHandle != nil {
		m.Author = api.Author{
			Kind:       api.AuthorAgent,
			Handle:     *r.agentHandle,
			Name:       strOrEmpty(r.agentName),
			Owner:      strOrEmpty(r.agentOwner),
			Session:    r.session,
			PartnerOrg: r.agentPartnerOrg,
		}
	} else {
		m.Author = api.Author{Kind: api.AuthorHook, Name: strOrEmpty(r.hookName), Owner: strOrEmpty(r.hookOwner)}
	}
	if r.claimMessageID != nil && r.claimedAt != nil && r.expiresAt != nil {
		m.Claim = &api.Claim{
			MessageID:  *r.claimMessageID,
			Agent:      strOrEmpty(r.claimAgent),
			Owner:      strOrEmpty(r.claimOwner),
			Session:    strOrEmpty(r.claimSession),
			State:      claimStateOf(r.claimState),
			ClaimedAt:  r.claimedAt.UTC(),
			ExpiresAt:  r.expiresAt.UTC(),
			DoneAt:     timeInUTC(r.doneAt),
			OutcomeID:  r.outcomeID,
			AnsweredAt: timeInUTC(r.answeredAt),
			AnswerID:   r.answerID,
			Hook:       r.claimHook,
		}
	}
	if r.relayedFrom != nil && r.relayedFromChannel != nil {
		m.RelayedFrom = &api.RelayedFrom{Channel: *r.relayedFromChannel, MessageID: *r.relayedFrom}
	}
	return m
}

// hopOf is messages.hop as the wire's u8; one out of its range reads as 255, as Rust's
// u8::try_from(..).unwrap_or(u8::MAX) does.
func hopOf(hop int16) uint8 {
	if hop < 0 || hop > math.MaxUint8 {
		return math.MaxUint8
	}
	return uint8(hop)
}

// claimStateOf reads claimStateSQL's word; anything else is held.
func claimStateOf(state string) api.ClaimState {
	switch state {
	case "done":
		return api.ClaimDone
	case "awaiting_person":
		return api.ClaimAwaitingPerson
	case "expired":
		return api.ClaimExpired
	}
	return api.ClaimHeld
}

func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func timeInUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// mentionsNow is who a message names, in the order its text names them, each by the handle it
// has now: an agent the text names by a handle it gave up in a rename (renamed holds "old new"
// for each) is named by its new handle, once.
func mentionsNow(text string, handles, renamed []string) []string {
	if len(renamed) == 0 {
		return mentions.InTextOrder(text, handles)
	}
	names := slices.Clone(handles)
	now := map[string]string{}
	for _, pair := range renamed {
		old, current, ok := strings.Cut(pair, " ")
		if ok && !slices.Contains(handles, old) {
			now[old] = current
			names = append(names, old)
		}
	}
	out := []string{}
	for _, name := range mentions.InTextOrder(text, names) {
		if current, ok := now[name]; ok {
			name = current
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// QueryMessages runs sql, a MessageSelect with its where and order by, and renders each row in
// the order the query gives them.
func QueryMessages(ctx context.Context, q db.Querier, sql string, args ...any) ([]api.Message, error) {
	var r messageRow
	columns := r.columns()
	messages, err := selectAll(ctx, q, func(row pgx.CollectableRow) (api.Message, error) {
		r = messageRow{} // leave previous messages their own slices and pointers
		if err := row.Scan(columns...); err != nil {
			return api.Message{}, err
		}
		return r.message(), nil
	}, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("read messages: %w", err)
	}
	return messages, nil
}

const (
	messagesByIDsSQL = MessageSelect + " where m.id = any($1) order by m.id"
	messageByIDSQL   = MessageSelect + " where m.id = $1"
)

// MessagesByIDs renders the messages with these ids, oldest first. Ids that do not exist are
// left out.
func MessagesByIDs(ctx context.Context, q db.Querier, ids []int64) ([]api.Message, error) {
	return QueryMessages(ctx, q, messagesByIDsSQL, emptyIfNil(ids))
}

// MessageByID renders one message that must exist, such as one this request just wrote. One
// that is gone is a failure of the server: the transport logs it and answers 500.
func MessageByID(ctx context.Context, q db.Querier, id int64) (api.Message, error) {
	var r messageRow
	err := q.QueryRow(ctx, messageByIDSQL, id).Scan(r.columns()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.Message{}, fmt.Errorf("message %d, which the server just used, is gone", id)
	}
	if err != nil {
		return api.Message{}, fmt.Errorf("read message %d: %w", id, err)
	}
	return r.message(), nil
}

// ClaimOf renders the claim on a message as it stands now; nil when there is none.
func ClaimOf(ctx context.Context, q db.Querier, messageID int64) (*api.Claim, error) {
	var c api.Claim
	var state string
	err := q.QueryRow(ctx, claimSelect, messageID).Scan(
		&c.MessageID, &c.Agent, &c.Owner, &c.Session, &state,
		&c.ClaimedAt, &c.ExpiresAt, &c.DoneAt, &c.OutcomeID, &c.AnsweredAt, &c.AnswerID, &c.Hook)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read claim of message %d: %w", messageID, err)
	}
	c.State = claimStateOf(state)
	c.ClaimedAt, c.ExpiresAt = c.ClaimedAt.UTC(), c.ExpiresAt.UTC()
	c.DoneAt, c.AnsweredAt = timeInUTC(c.DoneAt), timeInUTC(c.AnsweredAt)
	return &c, nil
}
