package core

// The audit log as a person reads it in the portal (SPEC.md, "The portal's overview"): every
// entry, newest first, except that an entry about a channel the person may not read keeps only
// its time, actor and action. What an entry is about is read from its action, target and detail,
// as each WriteAudit call writes them:
//
//   - channel.*, attachment.*, partner.* and gate.* name a channel in the target;
//   - message.redact and ask.person_ack name a message by its id in the target;
//   - partner.inbound_message, gate.* and ask.person_ack name a channel in detail.channel;
//   - any other target that is the name of a channel is taken as naming it, too.
//
// A channel that is no longer there (channel.remove) counts as one the person may not read.

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

// LedgerEntry is an audit entry as a person sees it.
type LedgerEntry struct {
	api.AuditEntry
	// Hidden: the entry concerns a channel the person may not read, and its target and detail
	// are left out (empty and null).
	Hidden bool
}

// PersonLedger is one page of the audit log for a person, newest first.
type PersonLedger struct {
	Entries []LedgerEntry
	// More: older entries are there, below the last of Entries.
	More bool
	// Verify is the chain check, when it was asked for.
	Verify *api.AuditVerifyResponse
	// Readable: the person may read a channel. Without one they see nothing here.
	Readable bool
}

// targetIsChannel: the action's target is always a channel's name.
func targetIsChannel(action string) bool {
	for _, prefix := range []string{"channel.", "attachment.", "partner.", "gate."} {
		if strings.HasPrefix(action, prefix) {
			return true
		}
	}
	return false
}

// targetIsMessage: the action's target is a message's id.
func targetIsMessage(action string) bool {
	return action == "message.redact" || action == "ask.person_ack"
}

// PersonLedger is a page of the audit log for person, newest first by id, below before when it
// is given, with the entries about a channel they may not read hidden; with verify, the chain
// check too. Nothing for a person without a live agent or of a partner organisation, who may
// read no channel.
func (s *Service) PersonLedger(ctx context.Context, person int64, before *int64, verify bool) (PersonLedger, error) {
	q := s.DB.Pool
	channels, err := personChannels(ctx, q, person)
	if err != nil || len(channels) == 0 {
		return PersonLedger{}, err
	}
	out := PersonLedger{Readable: true}
	if verify {
		v, err := s.VerifyAuditChain(ctx)
		if err != nil {
			return PersonLedger{}, err
		}
		out.Verify = &v
	}
	below := int64(math.MaxInt64)
	if before != nil {
		below = *before
	}
	entries, err := queryAudit(ctx, q, auditSelect+" where id < $1 order by id desc limit $2", below, PersonPageSize+1)
	if err != nil {
		return PersonLedger{}, err
	}
	if len(entries) > PersonPageSize {
		entries, out.More = entries[:PersonPageSize], true
	}

	readable := map[string]bool{}
	readableIDs := map[int64]bool{}
	for _, ch := range channels {
		readable[ch.Name], readableIDs[ch.ID] = true, true
	}
	// The messages and the names of channels the entries name, looked up together.
	var messageIDs []int64
	var names []string
	for _, e := range entries {
		switch {
		case targetIsMessage(e.Action):
			if id, err := strconv.ParseInt(e.Target, 10, 64); err == nil {
				messageIDs = append(messageIDs, id)
			}
		case !targetIsChannel(e.Action) && !readable[e.Target]:
			names = append(names, e.Target)
		}
	}
	messageChannel := map[int64]int64{}
	if len(messageIDs) > 0 {
		rows, err := q.Query(ctx, "select id, channel_id from messages where id = any($1)", messageIDs)
		if err != nil {
			return PersonLedger{}, fmt.Errorf("find the channels of the audit log's messages: %w", err)
		}
		var id, channel int64
		if _, err := pgx.ForEachRow(rows, []any{&id, &channel}, func() error {
			messageChannel[id] = channel
			return nil
		}); err != nil {
			return PersonLedger{}, fmt.Errorf("find the channels of the audit log's messages: %w", err)
		}
	}
	isChannel := map[string]bool{}
	if len(names) > 0 {
		found, err := selectAll(ctx, q, pgx.RowTo[string], "select name from channels where name = any($1)", names)
		if err != nil {
			return PersonLedger{}, fmt.Errorf("find the channels the audit log names: %w", err)
		}
		for _, name := range found {
			isChannel[name] = true
		}
	}

	for _, e := range entries {
		hidden := false
		switch {
		case targetIsChannel(e.Action):
			hidden = !readable[e.Target]
		case targetIsMessage(e.Action):
			id, err := strconv.ParseInt(e.Target, 10, 64)
			channel, found := messageChannel[id]
			hidden = err != nil || !found || !readableIDs[channel]
		default:
			hidden = isChannel[e.Target] && !readable[e.Target]
		}
		if channel, ok := e.Detail.Get("channel").AsString(); ok && !readable[channel] {
			hidden = true
		}
		if hidden {
			e.Target, e.Detail = "", jsonx.Null()
		}
		out.Entries = append(out.Entries, LedgerEntry{AuditEntry: e, Hidden: hidden})
	}
	return out, nil
}
