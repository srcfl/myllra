package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/mcpevents"
)

// Events is opt-in. The operator specifies the one expected HTTPS callback host.
type Events struct {
	svc    *core.Service
	host   string
	client *http.Client
}

func NewEvents(svc *core.Service, host string, brokerEnabled bool) (*Events, error) {
	if host == "" {
		return nil, nil
	}
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || u.Hostname() != host || !strings.Contains(host, ".") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("MYLLRA_MCP_EVENT_CALLBACK_HOST must be an exact HTTPS hostname, without a URL, port or path")
	}
	if !brokerEnabled || svc.Cipher == nil {
		return nil, errors.New("MCP Events require brokered OAuth and MYLLRA_ENCRYPTION_KEY")
	}
	client, err := egress.NewClient(false)
	if err != nil {
		return nil, err
	}
	return &Events{svc: svc, host: host, client: client}, nil
}

func (e *Events) callback(raw string) (*egress.Address, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host != e.host || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("callback is not on the configured HTTPS host")
	}
	return egress.CheckURL(raw, false, egress.Webhook)
}

// refusedHost is the host of a callback that is not on the configured one, or "" if that is not
// what is wrong with it. The client picks the host and does not publish it, so the operator learns
// from this what to configure. Never the rest of the URL: its path may be all that guards the
// callback.
func (e *Events) refusedHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == e.host {
		return ""
	}
	if host := u.Hostname(); len(host) <= maxHostname {
		return host
	}
	return ""
}

// maxHostname is the longest name DNS has.
const maxHostname = 253

type eventParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments" serde:"default"`
	Delivery  struct {
		Mode string `json:"mode"`
		URL  string `json:"url"`
		// An unsubscribe has none. A subscribe without one fails when its challenge is signed.
		Secret string `json:"secret" serde:"default"`
	} `json:"delivery"`
	TTL    *int64  `json:"ttlMs"`
	Cursor *string `json:"cursor"`
}

func eventReady(x exchange) bool {
	return x.events != nil && x.caller != nil && x.caller.PartnerOrgID == nil &&
		x.caller.OAuthClientID != "" && x.caller.OAuthFamilyID != "" && x.caller.RequireScope("read") == nil
}

func initializeWithEvents(_ context.Context, x exchange, params jsonx.Value) (any, *RPCError) {
	got, e := initialize(params)
	if e != nil {
		return got, e
	}
	if eventReady(x) {
		res := got.(initializeResult)
		res.Capabilities.Events = &struct{}{}
		return res, nil
	}
	return got, nil
}

func eventList(_ context.Context, x exchange, _ jsonx.Value) (any, *RPCError) {
	if !eventReady(x) {
		return map[string]any{"events": []any{}}, nil
	}
	str := map[string]any{"type": "string"}
	obj := func(p map[string]any, r ...string) map[string]any {
		o := map[string]any{"type": "object", "properties": p, "additionalProperties": false}
		if len(r) != 0 {
			o["required"] = r
		}
		return o
	}
	return map[string]any{"events": []any{map[string]any{
		"name": mcpevents.AskReceived, "description": "A Myllra ask explicitly addressed to this connected agent.",
		"delivery": []string{"webhook"}, "inputSchema": obj(map[string]any{}),
		"payloadSchema": obj(map[string]any{"message_id": str, "agent_id": str, "text": str}, "message_id", "agent_id", "text"),
	}}}, nil
}

func eventInput(x exchange, params jsonx.Value) (eventParams, *RPCError) {
	var p eventParams
	if !eventReady(x) {
		return p, invalidParams("Events require a linked OAuth agent with read access.")
	}
	if err := readParams(params, &p, "invalid event params", func(string) string { return "invalid event params" }); err != nil {
		return p, err
	}
	if p.Name != mcpevents.AskReceived || len(p.Arguments) != 0 || p.Delivery.Mode != "webhook" || p.Delivery.URL == "" || p.Cursor != nil {
		return p, invalidParams("Expected ask.received with no filters or replay cursor and webhook delivery.")
	}
	if p.TTL != nil && *p.TTL < 0 {
		return p, invalidParams("ttlMs must be nonnegative.")
	}
	return p, nil
}

func eventTTL(p eventParams) time.Duration {
	if p.TTL != nil {
		return time.Duration(min(max(*p.TTL, 60_000), 86_400_000)) * time.Millisecond
	}
	return 24 * time.Hour
}

func eventInternal() *RPCError {
	return &RPCError{Code: InternalErrorCode, Message: "MCP event subscription failed."}
}

func eventSubscriptionID(x exchange, p eventParams) string {
	raw, _ := json.Marshal([]any{x.caller.OwnerID, x.caller.AgentID, x.caller.OAuthClientID, x.caller.OAuthFamilyID, p.Name, p.Delivery.URL})
	sum := sha256.Sum256(raw)
	return "sub_" + hex.EncodeToString(sum[:])
}

func eventSubscribe(ctx context.Context, x exchange, params jsonx.Value) (any, *RPCError) {
	p, e := eventInput(x, params)
	if e != nil {
		return nil, e
	}
	id := eventSubscriptionID(x, p)
	addr, err := x.events.callback(p.Delivery.URL)
	if err != nil {
		if host := x.events.refusedHost(p.Delivery.URL); host != "" {
			x.svc.Log.Warn("MCP event callback refused: not on the configured host",
				"callback_host", host, "configured_host", x.events.host, "agent", x.caller.Handle)
			return nil, invalidParams(fmt.Sprintf("Invalid HTTPS webhook callback: this server does not send to the host %q. Its operator sets the host in MYLLRA_MCP_EVENT_CALLBACK_HOST.", host))
		}
		return nil, invalidParams("Invalid HTTPS webhook callback.")
	}
	challengeBytes := make([]byte, 24)
	if _, err = rand.Read(challengeBytes); err != nil {
		return nil, eventInternal()
	}
	c := hex.EncodeToString(challengeBytes)
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": c})
	h, err := mcpevents.SignedHeaders(id, "verify_"+c, p.Delivery.Secret, x.svc.Now(), body)
	if err != nil {
		return nil, invalidParams("Invalid Standard Webhooks signing secret.")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := addr.NewRequest(checkCtx, http.MethodPost, bytes.NewReader(body))
	if err != nil {
		return nil, invalidParams("Invalid HTTPS webhook callback.")
	}
	req.Header = h
	refused := &RPCError{Code: -32015, Message: "Callback challenge failed.", Data: map[string]string{"reason": "challenge_failed"}}
	resp, err := x.events.client.Do(req)
	if err != nil {
		if errors.Is(checkCtx.Err(), context.DeadlineExceeded) {
			refused.Data["reason"] = "timeout"
		}
		return nil, refused
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, refused
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(answer) > 4096 {
		return nil, refused
	}
	var echoed struct {
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(answer, &echoed) != nil || subtle.ConstantTimeCompare([]byte(echoed.Challenge), []byte(c)) != 1 {
		return nil, refused
	}
	sealed, err := x.svc.Cipher.Encrypt(p.Delivery.Secret, []byte("mcp-events:"+id))
	if err != nil {
		return nil, eventInternal()
	}
	expires := x.svc.Now().Add(eventTTL(p)).UTC()
	_, err = x.svc.DB.Pool.Exec(ctx, `
		insert into mcp_event_subscriptions(id,agent_id,owner_id,client_id,family_id,callback_url,signing_secret,expires_at,cursor)
		values($1,$2,$3,$4,$5,$6,$7,$8,(select coalesce(max(id),0) from messages))
		on conflict(id) do update set signing_secret=excluded.signing_secret,expires_at=excluded.expires_at,
			cursor=case when mcp_event_subscriptions.expires_at <= now() then excluded.cursor else mcp_event_subscriptions.cursor end,
			generation=mcp_event_subscriptions.generation+1,lease_until='epoch'`,
		id, x.caller.AgentID, x.caller.OwnerID, x.caller.OAuthClientID, x.caller.OAuthFamilyID, p.Delivery.URL, sealed, expires)
	if err != nil {
		return nil, eventInternal()
	}
	x.svc.Hub.Bump(math.MaxInt64)
	return map[string]any{"id": id, "refreshBefore": expires.Format(time.RFC3339Nano), "cursor": nil, "truncated": false}, nil
}

func eventUnsubscribe(ctx context.Context, x exchange, params jsonx.Value) (any, *RPCError) {
	p, e := eventInput(x, params)
	if e != nil {
		return nil, e
	}
	_, err := x.svc.DB.Pool.Exec(ctx, `delete from mcp_event_subscriptions where id=$1 and agent_id=$2 and owner_id=$3 and client_id=$4 and family_id=$5`,
		eventSubscriptionID(x, p), x.caller.AgentID, x.caller.OwnerID, x.caller.OAuthClientID, x.caller.OAuthFamilyID)
	if err != nil {
		return nil, eventInternal()
	}
	return struct{}{}, nil
}
