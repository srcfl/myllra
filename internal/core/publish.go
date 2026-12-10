package core

// The publish pipeline: one path for every message the server writes on someone's behalf. A
// post, a hook post, a done outcome and a gate release all go through Publish inside their own
// transaction and AfterPublish once it has committed. The Rust build repeated these steps at each
// call site (resolve_mentions, then write::insert, then reach::write_copies, then
// person_asks::notify_new); the SQL and the order of the effects stay as they were.
//
// What every published message shares:
//   - the messages_in_order trigger picks its id and holds the writers' lock until the
//     transaction ends, so the transaction stays short;
//   - an ask that names a live person of the host organisation waits for them (InsertMessage);
//   - the files it points to are locked before the writers' lock and checked after it, so it
//     points to none that went or expired meanwhile;
//   - its relayed copies, if any, go in with it or not at all;
//   - an ask that names people tells them so only once the message is there for them to see.

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// Publish writes msg inside tx, and the relayed copies of plan when plan is not nil, by the
// rules every published message shares. It returns the new id, or nil when client_id matched an
// earlier message of the same agent and nothing was written; then no copy is written either,
// since the first post wrote them. c sends the copies and may be nil when plan is. Call
// AfterPublish once tx has committed.
func (s *Service) Publish(ctx context.Context, tx db.Querier, msg *NewMessage, plan *ReachPlan, c *Caller, channel string) (id *int64, relayed []api.Relayed, err error) {
	files, err := lockFilesToLink(ctx, tx, msg.ChannelID, msg.Attachments)
	if err != nil {
		return nil, nil, err
	}
	id, err = InsertMessage(ctx, tx, msg)
	if err != nil || id == nil {
		return id, nil, err
	}
	// The writers' lock is held now: what is still there at this moment may be pointed to.
	if err := s.checkFilesToLink(files); err != nil {
		return nil, nil, err
	}
	if err := linkAttachments(ctx, tx, "message_attachments", "message_id", *id, msg.Attachments); err != nil {
		return nil, nil, err
	}
	if plan == nil {
		return id, nil, nil
	}
	relayed, err = WriteCopies(ctx, tx, plan, c, channel, *id, msg.Text)
	if err != nil {
		return nil, nil, err
	}
	return id, relayed, nil
}

// AfterPublish runs what follows a commit, outside the transaction: an ask that names people
// tells each of them who has a notify address (NotifyNewAsk). A failure only goes to the log.
func (s *Service) AfterPublish(ctx context.Context, id int64, msg *NewMessage) {
	if msg.Ask && len(msg.Mentions.PersonIDs) > 0 {
		s.NotifyNewAsk(ctx, id)
	}
}
