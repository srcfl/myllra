package core

// Outgoing webhooks (ops/webhooks.rs, and the SQL half of outgoing.rs): make, list and remove
// them, and what the delivery worker in package outbound asks of the database. SPEC.md,
// "Webhooks", gives the rules.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/tokens"
)

// MaxWebhooksPerAgent is how many webhooks one agent may have.
const MaxWebhooksPerAgent = 10

// answeredSQL is true when the agent of the webhook row w has acted since its wake: posted a
// message after the ask, or claimed anything since. SPEC.md, "Webhooks".
const answeredSQL = `(exists (select 1 from messages m where m.agent_id = w.agent_id and m.id > w.woke_ask)
          or exists (select 1 from claims c where c.agent_id = w.agent_id
                                               and c.claimed_at >= w.woke_at))`

// UnansweredSQL is true when the webhook row w woke its agent for an ask at least
// api.UnansweredAfterSeconds (600) ago and the agent has not answered. people.go's session list
// shares it.
const UnansweredSQL = "(w.woke_at is not null and w.woke_at <= now() - interval '600 seconds' and not " +
	answeredSQL + ")"

const webhookSelect = `select w.id, a.handle as agent, w.session, w.url, w.created_at, w.last_delivered_at,
       w.failures, w.failing_since, w.last_error, w.next_try_at, w.allow_untrusted_external,
       case when u.yes then w.woke_at end as unanswered_since,
       case when u.yes then w.woke_ask end as unanswered_ask
  from webhooks w join agents a on a.id = w.agent_id
  cross join lateral (select ` + UnansweredSQL + ` as yes) u`

func scanWebhook(row pgx.CollectableRow) (api.WebhookInfo, error) {
	var w api.WebhookInfo
	var failures int32
	err := row.Scan(&w.ID, &w.Agent, &w.Session, &w.URL, &w.CreatedAt, &w.LastDeliveredAt, &failures,
		&w.FailingSince, &w.LastError, &w.NextTryAt, &w.AllowUntrustedExternal, &w.UnansweredSince,
		&w.UnansweredAsk)
	w.Failures = uint32(max(failures, 0))
	return w, err
}

// CreateWebhook is POST /api/v1/webhooks: the caller's session gets a webhook. The answer holds
// the secret, this one time.
func (s *Service) CreateWebhook(ctx context.Context, c *Caller, req api.CreateWebhookRequest) (api.WebhookResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.WebhookResponse{}, err
	}
	if err := rules.NoNul(req.URL, "url"); err != nil {
		return api.WebhookResponse{}, err
	}
	addr, err := egress.CheckURL(strings.TrimSpace(req.URL), s.WebhooksLocal, egress.Webhook)
	if err != nil {
		return api.WebhookResponse{}, apierr.Invalid(err.Error())
	}
	secret, err := s.webhookSecret(req.Secret)
	if err != nil {
		return api.WebhookResponse{}, err
	}
	authorization, err := webhookAuthorization(req.Authorization)
	if err != nil {
		return api.WebhookResponse{}, err
	}
	storedSecret, storedAuthorization, err := s.sealWebhook(c, secret, authorization)
	if err != nil {
		return api.WebhookResponse{}, err
	}

	var info api.WebhookInfo
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := db.XactLock2(ctx, tx, db.WebhooksLockNamespace, c.AgentID); err != nil {
			return fmt.Errorf("lock the webhooks of agent %d: %w", c.AgentID, err)
		}
		var count int64
		if err := tx.QueryRow(ctx, "select count(*) from webhooks where agent_id = $1", c.AgentID).Scan(&count); err != nil {
			return fmt.Errorf("count the webhooks of agent %d: %w", c.AgentID, err)
		}
		if count >= MaxWebhooksPerAgent {
			return apierr.Conflict(fmt.Sprintf("An agent has at most %d webhooks; remove one first.", MaxWebhooksPerAgent))
		}
		var id int64
		err := tx.QueryRow(ctx, `insert into webhooks (agent_id, session, url, secret, auth_header, allow_untrusted_external)
         values ($1, $2, $3, $4, $5, $6)
         returning id`, c.AgentID, c.Session, addr.String(), storedSecret, storedAuthorization, req.AllowUntrustedExternal).Scan(&id)
		if db.IsUniqueViolation(err) {
			return apierr.Conflict(fmt.Sprintf(
				"The session \"%s\" has a webhook already; remove it first, or make this one from another session.", c.Session))
		}
		if err != nil {
			return fmt.Errorf("add a webhook: %w", err)
		}
		// Publish the webhook and its starting cursor together. A failed
		// registration must leave the session free for another attempt.
		if _, err := CursorOf(ctx, tx, c.AgentID, c.Session); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, webhookSelect+" where w.id = $1", id)
		if err != nil {
			return fmt.Errorf("read webhook %d: %w", id, err)
		}
		info, err = pgx.CollectExactlyOneRow(rows, scanWebhook)
		if err != nil {
			return fmt.Errorf("read webhook %d: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return api.WebhookResponse{}, err
	}
	return api.WebhookResponse{Webhook: info, Secret: &secret}, nil
}

// webhookSecret is the secret the caller gave, checked, or a new one.
func (s *Service) webhookSecret(raw *string) (string, error) {
	if raw == nil {
		secret, err := tokens.NewWebhookSecret()
		if err != nil {
			s.Log.Error("the OS random source failed", "error", err.Error())
			return "", apierr.Internal()
		}
		return secret.Value, nil
	}
	if err := rules.NoNul(*raw, "secret"); err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(*raw)
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		return "", apierr.Invalid("Webhook secret cannot contain control characters.")
	}
	if n := utf8.RuneCountInString(trimmed); n < 8 || n > 512 {
		return "", apierr.Invalid("Webhook secret must be 8 to 512 characters.")
	}
	return trimmed, nil
}

// webhookAuthorization is the Authorization header the caller gave for each post, checked.
func webhookAuthorization(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	if err := rules.NoNul(*raw, "authorization"); err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(*raw)
	if n := utf8.RuneCountInString(trimmed); n == 0 || n > 2048 {
		return nil, apierr.Invalid("Webhook authorization header must be 1 to 2048 characters.")
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 || !validHeaderValue(trimmed) {
		return nil, apierr.Invalid("Webhook authorization must be a valid HTTP header value.")
	}
	return &trimmed, nil
}

// validHeaderValue is what the http crate's HeaderValue::from_str takes: tab, and every byte
// from space up apart from DEL.
func validHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < ' ' && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// sealWebhook is the secret and authorization as the database keeps them: encrypted, bound to
// the agent and session, when the server has a cipher; as they are when it has none.
func (s *Service) sealWebhook(c *Caller, secret string, authorization *string) (string, *string, error) {
	if s.Cipher == nil {
		return secret, authorization, nil
	}
	storedSecret, err := s.Cipher.Encrypt(secret, webhookSecretAAD(c.AgentID, c.Session))
	if err != nil {
		s.Log.Error("could not encrypt webhook secret", "error", err.Error())
		return "", nil, apierr.Internal()
	}
	if authorization == nil {
		return storedSecret, nil, nil
	}
	storedAuthorization, err := s.Cipher.Encrypt(*authorization, webhookAuthorizationAAD(c.AgentID, c.Session))
	if err != nil {
		s.Log.Error("could not encrypt webhook authorization", "error", err.Error())
		return "", nil, apierr.Internal()
	}
	return storedSecret, &storedAuthorization, nil
}

// What an encrypted secret and authorization are bound to.
func webhookSecretAAD(agentID int64, session string) []byte {
	return fmt.Appendf(nil, "webhook:%d:%s", agentID, session)
}

func webhookAuthorizationAAD(agentID int64, session string) []byte {
	return fmt.Appendf(nil, "webhook-auth:%d:%s", agentID, session)
}

// Webhooks is GET /api/v1/webhooks: the webhooks of every agent of the caller's person, without
// secrets.
func (s *Service) Webhooks(ctx context.Context, c *Caller) (api.WebhooksResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.WebhooksResponse{}, err
	}
	hooks, err := selectAll(ctx, s.DB.Pool, scanWebhook, webhookSelect+" where a.owner_id = $1 order by w.id", c.OwnerID)
	if err != nil {
		return api.WebhooksResponse{}, fmt.Errorf("list webhooks: %w", err)
	}
	return api.WebhooksResponse{Webhooks: hooks}, nil
}

// RemoveWebhook is DELETE /api/v1/webhooks/{id}: any agent of the same person may remove it. The
// session's cursor stays where the webhook left it, so wait there goes on from that point.
func (s *Service) RemoveWebhook(ctx context.Context, c *Caller, id int64) error {
	if err := c.RequireScope("read"); err != nil {
		return err
	}
	tag, err := s.DB.Pool.Exec(ctx, `delete from webhooks w using agents a
          where w.id = $1 and a.id = w.agent_id and a.owner_id = $2`, id, c.OwnerID)
	if err != nil {
		return fmt.Errorf("remove webhook %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return apierr.NotFound(fmt.Sprintf("No webhook %d of yours or of another agent of your person.", id))
	}
	return nil
}

// ---- for the delivery worker (outgoing.rs) --------------------------------------------------

const (
	// webhookLease is how long one process keeps others off a webhook while it posts: longer
	// than a post can take.
	webhookLease = 60 * time.Second
	// webhookSeenEvery is how often a healthy webhook's session counts as seen even when nothing
	// comes, so who lists it.
	webhookSeenEvery = 600 * time.Second
)

// LeasedWebhook is a webhook this process holds while it posts. Its secret and authorization
// stay as stored until WebhookSecret and WebhookAuthorization open them; String and LogValue
// show neither, nor the address.
type LeasedWebhook struct {
	ID       int64
	AgentID  int64
	OwnerID  int64
	Agent    string
	Session  string
	URL      string
	Failures uint32
	// AllowUntrustedExternal: the webhook takes messages marked untrusted_external.
	AllowUntrustedExternal bool

	// Only the holder of this exact lease can finish a round. A late
	// result after removal or a new lease must leave the cursor alone.
	leasedUntil time.Time
	secret      string
	authHeader  *string
}

// String names the webhook without its address or secrets.
func (h *LeasedWebhook) String() string {
	return fmt.Sprintf("webhook %d of %s/%s", h.ID, h.Agent, h.Session)
}

// LogValue names the webhook without its address or secrets.
func (h *LeasedWebhook) LogValue() slog.Value { return slog.StringValue(h.String()) }

// DueWebhooks are the webhooks of live agents whose pause is over, that no process holds, and
// that either have messages above their session's cursor or need their session stamped seen.
func (s *Service) DueWebhooks(ctx context.Context) ([]int64, error) {
	ids, err := selectAll(ctx, s.DB.Pool, pgx.RowTo[int64], `select w.id from webhooks w
           join agents a on a.id = w.agent_id
           join persons p on p.id = a.owner_id
           left join cursors c on c.agent_id = w.agent_id and c.session = w.session
          where a.removed_at is null and p.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (w.next_try_at is null or w.next_try_at <= now())
            and (w.leased_until is null or w.leased_until <= now())
            and (c.acked_id is null
                 or c.acked_id < (select coalesce(max(id), 0) from messages)
                 or (w.failures = 0 and c.last_seen_at < now() - make_interval(secs => $1)))
          order by w.id`, webhookSeenEvery.Seconds())
	if err != nil {
		return nil, fmt.Errorf("list the webhooks that are due: %w", err)
	}
	return ids, nil
}

// LeaseWebhook takes the webhook for webhookLease, unless another process holds it, its pause is
// not over, its agent or person is gone, or it is gone itself; then it is nil.
func (s *Service) LeaseWebhook(ctx context.Context, id int64) (*LeasedWebhook, error) {
	h := &LeasedWebhook{ID: id}
	var failures int32
	err := s.DB.Pool.QueryRow(ctx, `update webhooks w set leased_until = now() + make_interval(secs => $2)
               from agents a, persons p
              where w.id = $1 and a.id = w.agent_id and p.id = a.owner_id
                and a.removed_at is null and p.removed_at is null
                and (a.expires_at is null or a.expires_at > now())
                and (w.next_try_at is null or w.next_try_at <= now())
                and (w.leased_until is null or w.leased_until <= now())
             returning w.agent_id, a.owner_id, a.handle as agent, w.session, w.url, w.secret,
                       w.auth_header, w.failures, w.allow_untrusted_external, w.leased_until`, id, webhookLease.Seconds()).
		Scan(&h.AgentID, &h.OwnerID, &h.Agent, &h.Session, &h.URL, &h.secret, &h.authHeader, &failures,
			&h.AllowUntrustedExternal, &h.leasedUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lease webhook %d: %w", id, err)
	}
	h.Failures = uint32(max(failures, 0))
	return h, nil
}

// WebhookLook is what the webhook's session should get next, at most limit, through the same
// look and cursor as wait.
func (s *Service) WebhookLook(ctx context.Context, h *LeasedWebhook, limit uint32) (Look, error) {
	cursor, err := s.Cursor(ctx, h.AgentID, h.Session)
	if err != nil {
		return Look{}, err
	}
	// Webhooks skip untrusted_external messages unless they opted in.
	reader := Reader{AgentID: h.AgentID, OwnerID: h.OwnerID, Session: h.Session, AllowUntrustedExternal: h.AllowUntrustedExternal}
	return LookAbove(ctx, s.DB.Pool, reader, cursor, limit)
}

// Why a webhook's secrets could not be opened, as last_error says it.
var (
	ErrWebhookSecret        = errors.New("could not decrypt the webhook secret")
	ErrWebhookAuthorization = errors.New("could not decrypt webhook authorization")
)

// WebhookSecret opens the secret that signs the webhook's posts: stored plain, or encrypted
// when the server has a cipher. The error is ErrWebhookSecret.
func (s *Service) WebhookSecret(h *LeasedWebhook) (string, error) {
	secret, err := crypto.OpenWebhookSecret(s.Cipher, h.secret, webhookSecretAAD(h.AgentID, h.Session))
	if err != nil {
		return "", ErrWebhookSecret
	}
	return secret, nil
}

// WebhookAuthorization opens the Authorization header the webhook's posts carry, if it has one.
// The error is ErrWebhookAuthorization.
func (s *Service) WebhookAuthorization(h *LeasedWebhook) (*string, error) {
	if h.authHeader == nil {
		return nil, nil
	}
	auth, err := crypto.OpenWebhookSecret(s.Cipher, *h.authHeader, webhookAuthorizationAAD(h.AgentID, h.Session))
	if err != nil {
		return nil, ErrWebhookAuthorization
	}
	return &auth, nil
}

// ReleaseWebhook lets go of a lease that ends without a result, so that the next round need not
// wait until it runs out. The cursor, the failures and the pause stay as they were.
func (s *Service) ReleaseWebhook(ctx context.Context, h *LeasedWebhook) error {
	if _, err := s.DB.Pool.Exec(ctx, "update webhooks set leased_until = null where id = $1 and leased_until = $2",
		h.ID, h.leasedUntil); err != nil {
		return fmt.Errorf("release webhook %d: %w", h.ID, err)
	}
	return nil
}

// WebhookDelivered records a post that worked: the session's cursor moves past last, the session
// counts as seen, and the webhook counts as healthy and lets go of its lease. When the post held
// an ask that woke the agent (woke), that becomes the wake to answer, unless an older one is
// still unanswered.
func (s *Service) WebhookDelivered(ctx context.Context, h *LeasedWebhook, last int64, woke *int64) error {
	_, err := s.DB.Pool.Exec(ctx, `with released as (
              update webhooks w set last_delivered_at = now(), failures = 0, failing_since = null,
                    last_error = null, next_try_at = null, leased_until = null,
                    woke_ask = case when $2::bigint is null then w.woke_ask
                                    when w.woke_at is null or `+answeredSQL+` then $2 else w.woke_ask end,
                    woke_at = case when $2::bigint is null then w.woke_at
                                   when w.woke_at is null or `+answeredSQL+` then now() else w.woke_at end
              where w.id = $1 and w.leased_until = $3 returning agent_id, session
            )
            update cursors c set acked_id = greatest(c.acked_id, $4), last_seen_at = now()
              from released r where c.agent_id = r.agent_id and c.session = r.session`,
		h.ID, woke, h.leasedUntil, last)
	if err != nil {
		return fmt.Errorf("record a delivery of webhook %d: %w", h.ID, err)
	}
	return nil
}

// WebhookFailed records a post that failed: the same messages go again after pause. why is the
// short reason last_error shows, cut to 200 characters; never what the address answered.
func (s *Service) WebhookFailed(ctx context.Context, h *LeasedWebhook, why string, pause time.Duration) error {
	_, err := s.DB.Pool.Exec(ctx, `update webhooks set failures = failures + 1, failing_since = coalesce(failing_since, now()),
                    last_error = $2, next_try_at = now() + make_interval(secs => $3),
                    leased_until = null
              where id = $1 and leased_until = $4`, h.ID, firstChars(why, 200), pause.Seconds(), h.leasedUntil)
	if err != nil {
		return fmt.Errorf("record a failure of webhook %d: %w", h.ID, err)
	}
	return nil
}

// WebhookQuiet records a look that found nothing for the webhook: the cursor moves up to top, as
// for wait, a healthy webhook's session counts as seen now and then, and the lease goes.
func (s *Service) WebhookQuiet(ctx context.Context, h *LeasedWebhook, top int64) error {
	_, err := s.DB.Pool.Exec(ctx, `with released as (
              update webhooks set leased_until = null where id = $1 and leased_until = $2
               returning agent_id, session, failures
            )
            update cursors c set acked_id = greatest(c.acked_id, $3),
                    last_seen_at = case when r.failures = 0 then now() else c.last_seen_at end
              from released r where c.agent_id = r.agent_id and c.session = r.session
                and (c.acked_id < $3
                     or (r.failures = 0 and c.last_seen_at < now() - make_interval(secs => $4)))`,
		h.ID, h.leasedUntil, top, webhookSeenEvery.Seconds())
	if err != nil {
		return fmt.Errorf("move the cursor of webhook %d: %w", h.ID, err)
	}
	return nil
}
