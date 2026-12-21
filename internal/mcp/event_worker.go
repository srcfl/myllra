package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/srcfl/myllra/internal/mcpevents"
)

// Bound delivery to the same OAuth family and a live, scoped agent.
const mcpEventEligible = `exists (
	select 1 from agents a join persons p on p.id=a.owner_id
	where a.id=s.agent_id and p.id=s.owner_id and a.removed_at is null and p.removed_at is null
	and (a.expires_at is null or a.expires_at>now()) and p.partner_org_id is null and 'read'=any(a.scopes)
) and exists (
	select 1 from oauth_tokens t where t.agent_id=s.agent_id and t.person_id=s.owner_id
	and t.client_id=s.client_id and t.family_id=s.family_id and t.revoked_at is null
	and t.refresh_expires_at>now() and t.scopes ? 'read'
)`

const mcpEventLease = `with pick as (
	select s.id from mcp_event_subscriptions s where s.expires_at>now() and s.retry_at<=now() and s.lease_until<=now()
	and s.cursor < (select coalesce(max(id),0) from messages) and ` + mcpEventEligible + `
	order by s.retry_at,s.id limit 1 for update of s skip locked
) update mcp_event_subscriptions s set lease_until=now()+ interval '20 seconds',generation=s.generation+1
from pick where s.id=pick.id returning s.id,s.agent_id,s.owner_id,s.callback_url,s.signing_secret,s.cursor,s.failures,s.generation`

const mcpEventMessage = `select m.id,m.created_at,m.text from messages m join channels c on c.id=m.channel_id
where m.id>$1 and m.id<=$2 and m.ask and m.redacted_at is null and not m.untrusted_external
and m.agent_id is not null and m.agent_id<>$3 and $3=any(m.mention_agents)
and agent_can_see_channel($3,$4,c.id,c.kind,c.owner_id,c.restricted) order by m.id limit 1`

// Run drains committed-message notifications. Timers exist only for retrying
// work already seen (or recovering an error), never to poll from ChatGPT.
func (e *Events) Run(ctx context.Context) {
	defer e.client.CloseIdleConnections()
	svc := e.svc
	for ctx.Err() == nil {
		_, woke := svc.Hub.Subscribe()
		var err error
		for ctx.Err() == nil {
			var did bool
			did, err = e.deliveryRound(ctx)
			if err != nil || !did {
				break
			}
		}
		var deadline *time.Time
		if err == nil {
			err = svc.DB.Pool.QueryRow(ctx, `select min(greatest(s.retry_at,s.lease_until)) from mcp_event_subscriptions s
				where s.expires_at>now() and s.cursor < (select coalesce(max(id),0) from messages) and `+mcpEventEligible).Scan(&deadline)
		}
		var timer *time.Timer
		var due <-chan time.Time
		if err != nil && ctx.Err() == nil {
			// Don't put URLs, message text, or signing secrets in logs.
			svc.Log.Warn("MCP event worker will retry after an internal error")
			timer = time.NewTimer(5 * time.Second)
		} else if deadline != nil {
			timer = time.NewTimer(max(10*time.Millisecond, time.Until(*deadline)))
		}
		if timer != nil {
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-svc.Hub.Stopping():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-woke:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (e *Events) deliveryRound(ctx context.Context) (bool, error) {
	svc := e.svc
	var id, rawURL, secret string
	var agent, owner, cursor, generation int64
	var failures int
	db := svc.DB.Pool
	err := db.QueryRow(ctx, mcpEventLease).Scan(&id, &agent, &owner, &rawURL, &secret, &cursor, &failures, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var top, mid int64
	var at time.Time
	var bodyText string
	if err = db.QueryRow(ctx, `select coalesce(max(id),0) from messages`).Scan(&top); err != nil {
		return false, err
	}
	complete := func(n int64) (bool, error) {
		_, err := db.Exec(ctx, `update mcp_event_subscriptions set cursor=$3,lease_until='epoch',retry_at='epoch',failures=0 where id=$1 and generation=$2`, id, generation, n)
		return true, err
	}
	err = db.QueryRow(ctx, mcpEventMessage, cursor, top, agent, owner).Scan(&mid, &at, &bodyText)
	if errors.Is(err, pgx.ErrNoRows) {
		return complete(top)
	}
	if err != nil {
		return false, err
	}
	addr, err := e.callback(rawURL)
	if err != nil {
		// A callback from a previous host is no longer authorized.
		_, err = db.Exec(ctx, `delete from mcp_event_subscriptions where id=$1 and generation=$2`, id, generation)
		return true, err
	}
	key, err := svc.Cipher.DecryptEncrypted(secret, []byte("mcp-events:"+id))
	if err != nil {
		return false, err
	}
	// Recheck rights and redact/drop right before constructing the request.
	var active bool
	err = db.QueryRow(ctx, `select exists(select 1 from mcp_event_subscriptions s where s.id=$1 and s.generation=$2 and s.expires_at>now() and `+mcpEventEligible+`)`, id, generation).Scan(&active)
	if err != nil || !active {
		return false, err
	}
	err = db.QueryRow(ctx, mcpEventMessage, mid-1, mid, agent, owner).Scan(&mid, &at, &bodyText)
	if errors.Is(err, pgx.ErrNoRows) {
		return complete(mid)
	}
	if err != nil {
		return false, err
	}
	eventHash := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", id, mid)))
	eventID := "evt_" + hex.EncodeToString(eventHash[:])
	body, err := mcpevents.EncodeAsk(eventID, at, mcpevents.Ask{MessageID: fmt.Sprint(mid), AgentID: fmt.Sprint(agent), Text: bodyText})
	if err != nil {
		return complete(mid)
	}
	headers, err := mcpevents.SignedHeaders(id, eventID, key, svc.Now(), body)
	if err != nil {
		return false, err
	}
	post, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := addr.NewRequest(post, http.MethodPost, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header = headers
	resp, err := e.client.Do(req)
	status := 0
	if err == nil {
		status = resp.StatusCode
		_ = resp.Body.Close()
	}
	if status >= 200 && status < 300 {
		return complete(mid)
	}
	if status == 410 {
		_, err = db.Exec(ctx, `delete from mcp_event_subscriptions where id=$1 and generation=$2`, id, generation)
		return true, err
	}
	if (status != 0 && status != 408 && status != 429 && status < 500) || failures >= 7 {
		svc.Log.Warn("MCP event delivery stopped retrying", "http_status", status)
		return complete(mid)
	}
	_, err = db.Exec(ctx, `update mcp_event_subscriptions set failures=failures+1,retry_at=$3,lease_until='epoch' where id=$1 and generation=$2`,
		id, generation, svc.Now().Add((5*time.Second)<<failures))
	return true, err
}
