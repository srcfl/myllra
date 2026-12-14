package chat

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
)

// Server is all the client asks of Myllra; *client.Client has it. It has no Wait, Ack or Follow on
// purpose: see the package's documentation.
type Server interface {
	Me(ctx context.Context) (client.Reply[api.Me], error)
	Who(ctx context.Context, q *api.WhoQuery) (client.Reply[api.Who], error)
	Channels(ctx context.Context) (client.Reply[api.ChannelsResponse], error)
	Read(ctx context.Context, channel string, q *api.ReadQuery) (client.Reply[api.MessagesResponse], error)
	Message(ctx context.Context, messageID int64) (client.Reply[api.MessageResponse], error)
	Post(ctx context.Context, channel string, req *api.PostRequest) (client.Reply[api.PostResponse], error)
	Feed(ctx context.Context, after int64, opened func(), fn func(client.Event) error) error
}

const (
	// chatSession ends the label of every session that a person writes in here.
	chatSession = "tui"
	// webSession ends it in the web app (pwa/).
	webSession = "web"
)

// SessionLabel is the session a person writes in when they name none: the label the command line
// would use here, with /tui after it.
func SessionLabel(base string) string {
	if endsIn(base, chatSession) {
		return base
	}
	suffix := "/" + chatSession
	if rs := []rune(base); len(rs) > api.MaxSessionChars-len(suffix) {
		base = string(rs[:api.MaxSessionChars-len(suffix)])
	}
	return base + suffix
}

// FromPerson reports whether a session's label says that a person writes in it. The label is the
// client's own word and proves nothing, so a frontend shows the agent and the session beside it.
func FromPerson(session string) bool {
	return endsIn(session, chatSession) || endsIn(session, webSession)
}

// endsIn reports whether name is the last part of a session's label.
func endsIn(session, name string) bool {
	return session == name || strings.HasSuffix(session, "/"+name)
}

// hasNoFeed reports whether err is the answer of a server without GET /api/v1/feed.
func hasNoFeed(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// isRefusal reports whether the server answered that this key may not do it: no use to try again.
func isRefusal(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden)
}

func isTransient(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && (e.IsTransient() || e.Status == http.StatusTooManyRequests) ||
		errors.Is(err, context.DeadlineExceeded)
}
