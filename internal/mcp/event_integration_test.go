package mcp_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/mcp"
	"github.com/srcfl/myllra/internal/mcpevents"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/tokens"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stagedEvent struct{ id, body string }

func TestDirectedAskEventPush(t *testing.T) {
	d := testkit.NewDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	hub := db.NewHub()
	listener, err := db.Listen(ctx, d.Pool.Config().ConnConfig.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	pgDone := make(chan struct{})
	go func() { defer close(pgDone); listener.Run(ctx, hub) }()
	defer func() { cancel(); <-pgDone }()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	id := func(q string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := d.Pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	owner := id("insert into persons(handle,name) values('owner','Owner') returning id")
	ch := id("insert into channels(name,kind,owner_id) values('own-owner','own',$1) returning id", owner)
	agent := id("insert into agents(handle,name,kind,owner_id,scopes) values('dot','Dot','mcp',$1,array['read']) returning id", owner)
	sender := id("insert into agents(handle,name,kind,owner_id,scopes) values('writer','Writer','mcp',$1,array['read','write']) returning id", owner)
	exec("insert into oauth_clients(client_id,redirect_uris) values('test-host','[]')")
	access := "myllra_oa_staging_test_access_only"
	hash, refresh := tokens.Hash(access), tokens.Hash("refresh")
	exec(`insert into oauth_tokens(family_id,access_hash,refresh_hash,client_id,person_id,agent_id,scopes,access_expires_at,refresh_expires_at)
		values('test-family',$1,$2,'test-host',$3,$4,'["read"]',now()+interval '1 hour',now()+interval '1 day')`, hash[:], refresh[:], owner, agent)
	cipher, err := crypto.NewSecretCipher(strings.Repeat("x", 40))
	if err != nil {
		t.Fatal(err)
	}
	svc := core.New(core.Deps{DB: d, Hub: hub, Cipher: cipher, Limits: &core.Limits{}})
	var logged bytes.Buffer
	svc.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	events, err := mcp.NewEvents(svc, "callbacks.example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	delivered := make(chan stagedEvent, 8)
	secret := "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 24))
	events.SetTestEventTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var payload map[string]any
		if err = json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		if r.URL.Host != "callbacks.example.com" || r.URL.Scheme != "https" || r.Header.Get("X-MCP-Subscription-Id") == "" {
			return nil, errors.New("wrong callback")
		}
		if r.Header.Get("webhook-signature") == "" {
			return nil, errors.New("missing signature")
		}
		out := ""
		status := 200
		if payload["type"] == "verification" {
			reply, _ := json.Marshal(map[string]any{"challenge": payload["challenge"]})
			out = string(reply)
		} else {
			delivered <- stagedEvent{r.Header.Get("webhook-id"), string(raw)}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(out))}, nil
	}))
	handler := mcp.Handler(mcp.Deps{Svc: svc, Auth: auth.New(svc, auth.Config{}), PublicURL: "https://myllra.example.com", Events: events})
	rpc := func(method string, p any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": p})
		r := httptest.NewRequest(http.MethodPost, "https://myllra.example.com/mcp", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer "+access)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("%s %d: %s (%v)", method, w.Code, w.Body.String(), err)
		}
		return out
	}
	result := func(method string, p any) map[string]any {
		t.Helper()
		r := rpc(method, p)
		if r["error"] != nil {
			t.Fatalf("%s: %#v", method, r["error"])
		}
		return r["result"].(map[string]any)
	}
	initialized := result("initialize", map[string]string{"protocolVersion": "2025-11-25"})
	if _, ok := initialized["capabilities"].(map[string]any)["events"]; !ok {
		t.Fatal("no MCP Events capability")
	}
	if len(result("events/list", struct{}{})["events"].([]any)) != 1 {
		t.Fatal("missing directed ask event")
	}
	sub := map[string]any{"name": mcpevents.AskReceived, "arguments": map[string]string{}, "delivery": map[string]string{"mode": "webhook", "url": "https://callbacks.example.com/staging", "secret": secret}}
	bad := map[string]any{"name": mcpevents.AskReceived, "arguments": map[string]string{}, "delivery": map[string]string{"mode": "webhook", "url": "https://wrong.example.org/staging", "secret": secret}}
	refused, _ := rpc("events/subscribe", bad)["error"].(map[string]any)
	if refused == nil {
		t.Fatal("accepted off-host callback")
	}
	// The operator learns the host to configure from the log or the answer, but not the path or secret.
	for where, said := range map[string]string{"log": logged.String(), "answer": fmt.Sprint(refused["message"])} {
		if !strings.Contains(said, "wrong.example.org") {
			t.Errorf("the %s does not name the refused host: %s", where, said)
		}
		if strings.Contains(said, "/staging") || strings.Contains(said, secret) {
			t.Errorf("the %s tells more than the refused host: %s", where, said)
		}
	}
	// As OpenAI's guide shows it, an unsubscribe has the mode and URL, but no secret.
	unsub := map[string]any{"name": mcpevents.AskReceived, "arguments": map[string]string{}, "delivery": map[string]string{"mode": "webhook", "url": "https://callbacks.example.com/staging"}}
	if rpc("events/subscribe", unsub)["error"] == nil {
		t.Fatal("accepted a subscription without a signing secret")
	}
	first := result("events/subscribe", sub)["id"]
	if result("events/subscribe", sub)["id"] != first {
		t.Fatal("subscription wasn't idempotent")
	}
	if got := id("select count(*) from mcp_event_subscriptions"); got != 1 {
		t.Fatalf("subscriptions = %d", got)
	}
	done := make(chan struct{})
	go func() { defer close(done); events.Run(ctx) }()
	defer func() { cancel(); <-done }()
	post := func(target int64, external bool, body string) {
		t.Helper()
		exec(`insert into messages(channel_id,agent_id,text,ask,mention_agents,untrusted_external)
			values($1,$2,$3,true,array[$4::bigint],$5)`, ch, sender, body, target, external)
	}
	post(sender, false, "wrong target")
	post(agent, true, "untrusted")
	post(agent, false, "trusted staged ask")
	select {
	case event := <-delivered:
		if event.id == "" || !strings.Contains(event.body, "trusted staged ask") {
			t.Fatalf("wrong event: %s", event.body)
		}
	case <-ctx.Done():
		t.Fatal("directed ask did not trigger a push from the database notification")
	}
	result("events/unsubscribe", unsub)
	if got := id("select count(*) from mcp_event_subscriptions"); got != 0 {
		t.Fatal("unsubscribe did not remove the subscription")
	}
	post(agent, false, "stopped")
	select {
	case event := <-delivered:
		t.Fatalf("unexpected push: %s", event.body)
	case <-time.After(150 * time.Millisecond):
	}
}
