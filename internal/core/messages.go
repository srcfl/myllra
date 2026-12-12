package core

// Posting and reading messages (ops/messages.rs).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/secrets"
)

// maxReplies is the most replies GET /api/v1/messages/{id} returns.
const maxReplies int64 = 100

// repliesSQL reads the direct replies to message $1, oldest first, at most $2.
const repliesSQL = MessageSelect + " where m.reply_to = $1 order by m.id limit $2"

// Post is POST /api/v1/channels/{channel}/messages and the post tool. The transport answers 200
// for a duplicate, 202 for a post the partner gate holds (Gate.Status pending), 201 otherwise.
//
// A post to a partner:<org> channel goes through the gate (PostPartnerMessage). Any other post
// is checked, routed when it says to_person, placed in its chain when it is an ask, and written
// with the copies that reach whom it names (SPEC.md, "Reaching a person"), all in one
// transaction. When more than one client shares the agent, the answer says so (markShared).
func (s *Service) Post(ctx context.Context, c *Caller, channel string, req api.PostRequest) (api.PostResponse, error) {
	resp, err := s.post(ctx, c, channel, req)
	if err == nil {
		s.markShared(ctx, c, &resp)
	}
	return resp, err
}

// markShared adds to the answer of c's post the clients that share c's agent, with a warning,
// when there is more than one (SPEC.md, "Shared agents"). The post stands either way, so a
// failure to find out only goes to the log.
func (s *Service) markShared(ctx context.Context, c *Caller, resp *api.PostResponse) {
	clients, err := AgentClients(ctx, s.DB.Pool, []int64{c.AgentID})
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("could not tell whether an agent is shared", "error", err.Error())
		}
		return
	}
	if names := SharedBy(clients[c.AgentID]); names != nil {
		warning := SharedWarning(c.Handle, names)
		resp.SharedByClients, resp.Warning = names, &warning
	}
}

func (s *Service) post(ctx context.Context, c *Caller, channel string, req api.PostRequest) (api.PostResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.PostResponse{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.PostResponse{}, err
	}
	if ch.Kind == api.ChannelPartner {
		resp, _, err := s.PostPartnerMessage(ctx, c, ch, req)
		return resp, err
	}
	if err := rules.Text(req.Text); err != nil {
		return api.PostResponse{}, err
	}
	clientID, err := rules.ClientID(req.ClientID)
	if err != nil {
		return api.PostResponse{}, err
	}
	if err := RefuseSecrets(req.Text); err != nil {
		return api.PostResponse{}, err
	}
	if req.ReplyTo != nil {
		if err := s.CheckReplyTarget(ctx, ch.ID, *req.ReplyTo); err != nil {
			return api.PostResponse{}, err
		}
	}
	if err := s.checkNewPostAttachments(ctx, c, ch.ID, sentAsMessageSQL, clientID, req.Attachments); err != nil {
		return api.PostResponse{}, err
	}
	if err := limitHit(s.rateLimits().AgentPosts, c.AgentID); err != nil {
		return api.PostResponse{}, err
	}

	text := req.Text
	var route *personRoute
	if req.ToPerson != nil {
		if route, err = s.routeToPerson(ctx, c, *req.ToPerson, req.Intent, req.Text); err != nil {
			return api.PostResponse{}, err
		}
		text = route.text
	}

	named, err := s.ResolveMentions(ctx, text, c.PartnerOrgID)
	if err != nil {
		return api.PostResponse{}, err
	}
	var routedAgent *int64
	if route != nil {
		routedAgent = &route.agentID
		if !slices.Contains(named.AgentIDs, route.agentID) {
			named.AgentIDs = append(named.AgentIDs, route.agentID)
		}
	}
	unknown := slices.Clone(named.Unknown)
	var link ChainLink
	if req.Ask {
		if link, err = s.ChainForNewAsk(ctx, c, &named); err != nil {
			return api.PostResponse{}, err
		}
	}
	// Whom the post names that cannot see this channel: they get a copy in their own channel,
	// or, when nothing can reach them, the sender hears why. SPEC.md, "Reaching a person".
	plan, err := s.PlanReach(ctx, c, ch.ID, ch.Name, &named, routedAgent, req.Ask)
	if err != nil {
		return api.PostResponse{}, err
	}
	if refused := plan.RoutedUnreachable; refused != nil {
		return api.PostResponse{}, apierr.NotFound(fmt.Sprintf(
			"to_person cannot reach @%s: %s Nothing was posted.", refused.Handle, refused.Detail))
	}
	addressed := slices.Clone(named.PersonIDs)
	if route != nil && route.personID != nil && !slices.Contains(addressed, *route.personID) {
		addressed = append(addressed, *route.personID)
	}
	recipients, err := Catalog(ctx, s.DB.Pool, addressed)
	if err != nil {
		return api.PostResponse{}, err
	}
	msg := &NewMessage{
		ChannelID:   ch.ID,
		Author:      AgentAuthor(c.AgentID, c.Session),
		Text:        text,
		ReplyTo:     req.ReplyTo,
		Ask:         req.Ask,
		Mentions:    named,
		ClientID:    clientID,
		Chain:       link,
		Attachments: req.Attachments,
	}

	id, relayed, duplicate, err := s.publishPost(ctx, c, msg, &plan, ch.Name)
	if err != nil {
		return api.PostResponse{}, err
	}
	message, err := MessageByID(ctx, s.DB.Pool, id)
	if err != nil {
		return api.PostResponse{}, err
	}
	resp := api.PostResponse{
		Message:         message,
		UnknownMentions: unknown,
		Duplicate:       duplicate,
		Unreachable:     plan.Unreachable,
		Relayed:         relayed,
		Recipients:      recipients,
	}
	if route != nil {
		resp.Routing = &route.outcome
	}
	return resp, nil
}

// publishPost writes c's post msg and the copies of plan in one transaction: they go in
// together, or not at all. A post sent again with the same client_id writes nothing and answers
// with the first one (duplicate), whose copies were written the first time.
func (s *Service) publishPost(ctx context.Context, c *Caller, msg *NewMessage, plan *ReachPlan, channel string) (id int64, relayed []api.Relayed, duplicate bool, err error) {
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		inserted, copies, err := s.Publish(ctx, tx, msg, plan, c, channel)
		if err != nil {
			return err
		}
		if inserted != nil {
			id, relayed = *inserted, copies
			return nil
		}
		if msg.ClientID == nil {
			return fmt.Errorf("an insert without client_id into channel %d wrote nothing", msg.ChannelID)
		}
		duplicate = true
		if err := tx.QueryRow(ctx, "select id from messages where agent_id = $1 and client_id = $2",
			c.AgentID, *msg.ClientID).Scan(&id); err != nil {
			return fmt.Errorf("find the post sent before: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, nil, false, err
	}
	if !duplicate {
		s.AfterPublish(ctx, id, msg)
	}
	return id, relayed, duplicate, nil
}

// personRoute is what to_person resolved to: the text to post, which names the agent, and whom
// it reached.
type personRoute struct {
	text     string
	agentID  int64
	personID *int64
	outcome  api.RouteResponse
}

// routeToPerson resolves to_person with the intent (the text when none is given) and records
// the route; routedPost makes the post of it.
func (s *Service) routeToPerson(ctx context.Context, c *Caller, rawTo string, intent *string, text string) (*personRoute, error) {
	why := text
	if trimmed := nonBlank(intent); trimmed != nil {
		why = *trimmed
	}
	resolved, err := s.ResolveAndRecord(ctx, c, rawTo, why)
	if err != nil {
		return nil, err
	}
	return routedPost(resolved, rawTo, text)
}

// routedPost puts the agent a route picked at the front of text, unless text names it already,
// with a note of why when the route fell back to the person's default agent. Nothing to route
// to: 404 with the router's reason and suggestion.
func routedPost(resolved ResolvedRoute, rawTo, text string) (*personRoute, error) {
	out := resolved.Response
	if out.Outcome == api.RouteUnroutable {
		suggestion := ""
		if out.Suggestion != nil {
			suggestion = " " + *out.Suggestion
		}
		return nil, apierr.NotFound(out.Reason + suggestion)
	}
	if resolved.TargetAgentID == nil || out.TargetAgent == nil {
		return nil, apierr.Internal()
	}
	handle := *out.TargetAgent
	assembled := text
	if !slices.Contains(mentions.Parse(text), handle) {
		switch out.Outcome {
		case api.RouteMatched:
			assembled = fmt.Sprintf("@%s %s", handle, text)
		case api.RouteFallbackDefault, api.RouteAmbiguousFallback:
			person := strings.TrimLeft(strings.TrimSpace(rawTo), "@")
			if out.Person != nil {
				person = *out.Person
			}
			reason := strings.ReplaceAll(out.Reason, "@", "")
			assembled = fmt.Sprintf("@%s [routed via default for person %s: %s] %s", handle, person, reason, text)
		default:
			return nil, apierr.Internal()
		}
	}
	return &personRoute{
		text:     rules.Cut(assembled),
		agentID:  *resolved.TargetAgentID,
		personID: resolved.TargetPersonID,
		outcome:  out,
	}, nil
}

// RefuseSecrets is 422 secret_in_text when text holds what looks like a secret. The error names
// the shape, never the match.
func RefuseSecrets(text string) error {
	if shape, found := secrets.FirstShape(text); found {
		return apierr.SecretInText(shape)
	}
	return nil
}

// CheckReplyTarget refuses a reply_to that names no message in the channel. The caller may see
// that channel, so it may see the message too.
func (s *Service) CheckReplyTarget(ctx context.Context, channelID, replyTo int64) error {
	var found int64
	err := s.DB.Pool.QueryRow(ctx, "select id from messages where id = $1 and channel_id = $2",
		replyTo, channelID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.Invalid(fmt.Sprintf(
			"reply_to %d is not a message in this channel; answer a message in the channel you post to.", replyTo))
	}
	if err != nil {
		return fmt.Errorf("check reply_to: %w", err)
	}
	return nil
}

// Read is GET /api/v1/channels/{channel}/messages, oldest first. With after, the answer starts
// right after it; otherwise it is the newest limit messages, below before if that is given.
//
// No index serves a match on the text, so a read with query looks through at most
// rules.SearchWindow messages of what the other filters leave, and says where it stopped in
// SearchedTo when that cut it short (SPEC.md, "Routes"). The author is found first, so that a
// read by author runs on the indexes of messages by agent and by hook.
func (s *Service) Read(ctx context.Context, c *Caller, channel string, q api.ReadQuery) (api.MessagesResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.MessagesResponse{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.MessagesResponse{}, err
	}
	limit, err := rules.ReadLimit(q.Limit)
	if err != nil {
		return api.MessagesResponse{}, err
	}
	textFilter := nonBlank(q.Query)
	if textFilter != nil {
		if err := rules.NoNul(*textFilter, "query"); err != nil {
			return api.MessagesResponse{}, err
		}
	}
	authorFilter := nonBlank(q.Author)
	if authorFilter != nil {
		if err := rules.NoNul(*authorFilter, "author"); err != nil {
			return api.MessagesResponse{}, err
		}
	}
	scope := readScope{channelID: ch.ID, after: q.After, before: q.Before, up: q.After != nil}
	if authorFilter != nil {
		author, err := s.findAuthor(ctx, ch.ID, *authorFilter)
		if err != nil {
			return api.MessagesResponse{}, err
		}
		if author == nil {
			// No agent has that handle and no hook of the channel that name: nothing here is theirs.
			return api.MessagesResponse{Messages: []api.Message{}}, nil
		}
		scope.author = author
	}
	var edge *int64
	if textFilter != nil {
		if edge, err = s.searchEdge(ctx, scope); err != nil {
			return api.MessagesResponse{}, err
		}
		if edge != nil {
			scope = scope.endingAt(*edge)
		}
	}
	sql, args := scope.readSQL(textFilter, int64(limit))
	messages, err := QueryMessages(ctx, s.DB.Pool, sql, args...)
	if err != nil {
		return api.MessagesResponse{}, err
	}
	if !scope.up {
		slices.Reverse(messages)
	}
	if err := s.hideFilesFromCutOffGuest(ctx, c, messages); err != nil {
		return api.MessagesResponse{}, err
	}
	resp := api.MessagesResponse{Messages: messages}
	if edge != nil && len(messages) < int(limit) {
		resp.SearchedTo = edge
	}
	return resp, nil
}

// readAuthor is a read's author filter as messages store it: the agent with that handle and
// the channel's hooks with that name.
type readAuthor struct {
	agentID *int64
	hookIDs []int64
}

// findAuthor is who author names in the channel: the agent with that handle, removed or not, or
// with that alias from a rename (agent_handle), and the channel's hooks of that name, revoked or
// not, since a hook writes only in its own channel. nil when there is neither. Messages keep
// their author's id, so the agent's messages from before a rename are among them.
func (s *Service) findAuthor(ctx context.Context, channelID int64, author string) (*readAuthor, error) {
	var a readAuthor
	err := s.DB.Pool.QueryRow(ctx, `
        select (select id from agents where handle = agent_handle($2)),
               array(select id from hooks where channel_id = $1 and name = $2 order by id)`,
		channelID, author).Scan(&a.agentID, &a.hookIDs)
	if err != nil {
		return nil, fmt.Errorf("find the author to read: %w", err)
	}
	if a.agentID == nil && len(a.hookIDs) == 0 {
		return nil, nil
	}
	return &a, nil
}

// readScope is what a read of one channel looks through: the messages above after and below
// before, by author when one is given. up reads from after upwards; otherwise the read takes
// the newest first.
type readScope struct {
	channelID     int64
	after, before *int64
	author        *readAuthor
	up            bool
}

// where is the scope as SQL on messages m, with its values from $1 on in args.
func (r readScope) where(args *[]any) string {
	arg := func(v any) string {
		*args = append(*args, v)
		return fmt.Sprintf("$%d", len(*args))
	}
	where := "m.channel_id = " + arg(r.channelID) +
		" and m.id > coalesce(" + arg(r.after) + "::bigint, 0)" +
		" and m.id < coalesce(" + arg(r.before) + "::bigint, 9223372036854775807)"
	a := r.author
	if a == nil {
		return where
	}
	// Each test can use an index of its own: messages_agent, messages_hook.
	var byHook string
	if len(a.hookIDs) == 1 {
		byHook = "m.hook_id = " + arg(a.hookIDs[0])
	} else if len(a.hookIDs) > 1 {
		byHook = "m.hook_id = any(" + arg(a.hookIDs) + ")"
	}
	switch {
	case a.agentID != nil && byHook != "":
		return where + " and (m.agent_id = " + arg(*a.agentID) + " or " + byHook + ")"
	case a.agentID != nil:
		return where + " and m.agent_id = " + arg(*a.agentID)
	}
	return where + " and " + byHook
}

// order is the scope's order of id in SQL.
func (r readScope) order() string {
	if r.up {
		return "asc"
	}
	return "desc"
}

// searchEdge is the last message a search of the scope may look at: the rules.SearchWindow-th
// in the scope's order. nil when the scope holds no more than that, so the search reaches its
// end. It reads no text.
func (s *Service) searchEdge(ctx context.Context, r readScope) (*int64, error) {
	var args []any
	where := r.where(&args)
	args = append(args, rules.SearchWindow-1)
	sql := fmt.Sprintf("select m.id from messages m where %s order by m.id %s offset $%d limit 2",
		where, r.order(), len(args))
	ids, err := selectAll(ctx, s.DB.Pool, pgx.RowTo[int64], sql, args...)
	if err != nil {
		return nil, fmt.Errorf("find how far a search looks: %w", err)
	}
	if len(ids) < 2 {
		return nil, nil
	}
	return &ids[0], nil
}

// endingAt is the scope cut off after message edge, in its order.
func (r readScope) endingAt(edge int64) readScope {
	if r.up {
		before := edge + 1
		r.before = &before
	} else {
		after := edge - 1
		r.after = &after
	}
	return r
}

// readSQL reads the scope's messages whose text holds text (without regard to case) when it is
// given, at most limit, in the scope's order.
func (r readScope) readSQL(text *string, limit int64) (string, []any) {
	var args []any
	where := r.where(&args)
	if text != nil {
		args = append(args, *text)
		where += fmt.Sprintf(" and strpos(lower(m.text), lower($%d)) > 0", len(args))
	}
	args = append(args, limit)
	return MessageSelect + " where " + where + fmt.Sprintf(" order by m.id %s limit $%d", r.order(), len(args)), args
}

// nonBlank is s trimmed, or nil when nothing is left.
func nonBlank(s *string) *string {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// Get is GET /api/v1/messages/{id}: the message and its direct replies, oldest first.
func (s *Service) Get(ctx context.Context, c *Caller, id int64) (api.MessageResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.MessageResponse{}, err
	}
	if _, err := s.MessageMeta(ctx, c, id); err != nil {
		return api.MessageResponse{}, err
	}
	message, err := MessageByID(ctx, s.DB.Pool, id)
	if err != nil {
		return api.MessageResponse{}, err
	}
	replies, err := QueryMessages(ctx, s.DB.Pool, repliesSQL, id, maxReplies)
	if err != nil {
		return api.MessageResponse{}, err
	}
	one := []api.Message{message}
	if err := s.hideFilesFromCutOffGuest(ctx, c, one, replies); err != nil {
		return api.MessageResponse{}, err
	}
	return api.MessageResponse{Message: one[0], Replies: replies}, nil
}

// rateLimits are the Service's limits; none when it was made without any, as tests do.
func (s *Service) rateLimits() *Limits {
	if s.Limits == nil {
		return &Limits{}
	}
	return s.Limits
}

// limitHit counts one try against l for key: 429 rate_limited with Retry-After when it is over.
// A nil limiter counts nothing.
func limitHit(l *limits.RateLimiter[int64], key int64) error {
	if l == nil {
		return nil
	}
	if retryAfter, ok := l.Hit(key); !ok {
		return apierr.RateLimited(retryAfter)
	}
	return nil
}
