package core

import (
	"context"
	"fmt"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// feedBatch is how many messages a feed takes from the database at a time.
const feedBatch = 100

const (
	// feedStartSQL is where a feed starts: $1, the last message the client has, or the newest
	// message when it names none or one that is not there yet.
	feedStartSQL = `select least(coalesce($1::bigint, top), top)
          from (select coalesce(max(id), 0) as top from messages) newest`
	// feedSQL is the messages above $1 and up to $2 that agent $3 of person $4 may read. Who may
	// see a channel is asked once per channel, not once per message.
	feedSQL = MessageSelect + `
 where m.id > $1 and m.id <= $2
   and m.channel_id = any(array(select c.id from channels c
                                 where agent_can_see_channel($3, $4, c.id, c.kind, c.owner_id, c.restricted)))
 order by m.id
 limit $5`
)

// OpenFeed is GET /api/v1/feed before the first event: it gives the id the feed starts after.
// It makes no cursor and acks nothing.
func (s *Service) OpenFeed(ctx context.Context, c *Caller, after *int64) (int64, error) {
	if err := c.RequireScope("read"); err != nil {
		return 0, err
	}
	var start int64
	if err := s.DB.Pool.QueryRow(ctx, feedStartSQL, after).Scan(&start); err != nil {
		return 0, fmt.Errorf("find where a feed starts: %w", err)
	}
	return start, nil
}

// RunFeed is GET /api/v1/feed after OpenFeed: it sends every new message in the channels c may
// read into out, until ctx ends or the server stops, and closes out when it returns. What c may
// read is looked up each time. It holds no database connection while nothing comes.
func (s *Service) RunFeed(ctx context.Context, c *Caller, start int64, out chan<- api.Message) {
	defer close(out)
	if err := s.feed(ctx, c, start, out); err != nil && ctx.Err() == nil {
		s.Log.Warn("a feed stopped", "error", err.Error())
	}
}

func (s *Service) feed(ctx context.Context, c *Caller, from int64, out chan<- api.Message) error {
	for {
		// Subscribe before looking: a message that lands after the look still wakes us.
		w := s.subscribe()
		var top int64
		if err := s.DB.Pool.QueryRow(ctx, newestIDSQL).Scan(&top); err != nil {
			return fmt.Errorf("find the newest message id: %w", err)
		}
		if top > from {
			messages, err := QueryMessages(ctx, s.DB.Pool, feedSQL, from, top, c.AgentID, c.OwnerID, feedBatch)
			if err != nil {
				return err
			}
			if err := s.hideFilesFromCutOffGuest(ctx, c, messages); err != nil {
				return err
			}
			for _, m := range messages {
				select {
				case out <- m:
				case <-ctx.Done():
					return nil
				case <-s.Hub.Stopping():
					return nil
				}
			}
			if n := len(messages); n == feedBatch {
				from = messages[n-1].ID
				continue
			}
			// Ids become visible in order, so nothing up to top is still to come.
			from = top
		}
		if w.hold(ctx, from, time.Time{}) != holdLookAgain {
			return nil
		}
	}
}
