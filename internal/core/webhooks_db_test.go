package core_test

import (
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

func TestWebhookCreationRollsBackWhenItsCursorCannotBeMade(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("alice")
	a := w.agent("alice-a", p)
	w.exec("alter table cursors add constraint no_new_cursor check (false) not valid")
	req := api.CreateWebhookRequest{URL: "https://hooks.example.com/in"}
	if _, err := w.s.CreateWebhook(w.ctx, a, req); err == nil {
		t.Fatal("expected cursor creation to fail")
	}
	if n := w.id("select count(*) from webhooks"); n != 0 {
		t.Fatal("failed registration left a webhook holding the session")
	}
	w.exec("alter table cursors drop constraint no_new_cursor")
	w.webhook(a, req)
}

func (w *dlvWorld) lease(id int64) *core.LeasedWebhook {
	w.t.Helper()
	h, err := w.s.LeaseWebhook(w.ctx, id)
	if err != nil || h == nil {
		w.t.Fatalf("lease webhook %d: %v", id, err)
	}
	return h
}

func TestRemovedWebhookCannotMoveItsFormerSessionsCursor(t *testing.T) {
	for _, delivered := range []bool{true, false} {
		name := "quiet"
		if delivered {
			name = "delivery"
		}
		t.Run(name, func(t *testing.T) {
			w := newDlvWorld(t)
			p, own := w.person("alice")
			a, b := w.agent("alice-a", p), w.agent("alice-b", p)
			old := w.webhook(a, api.CreateWebhookRequest{URL: "https://hooks.example.com/old"})
			h := w.lease(old.Webhook.ID)
			msg := w.say(b, own, "waiting", dlvMsg{untrusted: !delivered})
			if err := w.s.RemoveWebhook(w.ctx, a, h.ID); err != nil {
				t.Fatal(err)
			}
			next := w.webhook(a, api.CreateWebhookRequest{URL: "https://hooks.example.com/new", AllowUntrustedExternal: true})
			// The old receiver finishes a post, or skips an untrusted message, after removal.
			var err error
			if delivered {
				err = w.s.WebhookDelivered(w.ctx, h, msg, nil)
			} else {
				err = w.s.WebhookQuiet(w.ctx, h, msg)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := w.s.WebhookLook(w.ctx, w.lease(next.Webhook.ID), 1)
			if err != nil || len(got.Messages) != 1 || got.Messages[0].ID != msg {
				t.Fatalf("new webhook missed the pending message: %v, %v", dlvIDs(got.Messages), err)
			}
		})
	}
}

func TestStaleWebhookResultCannotReleaseANewerLease(t *testing.T) {
	for _, result := range []string{"delivered", "failed", "quiet"} {
		t.Run(result, func(t *testing.T) {
			w := newDlvWorld(t)
			p, own := w.person("alice")
			a, b := w.agent("alice-a", p), w.agent("alice-b", p)
			made := w.webhook(a, api.CreateWebhookRequest{URL: "https://hooks.example.com/in"})
			msg := w.say(b, own, "waiting", dlvMsg{})
			old := w.lease(made.Webhook.ID)
			w.exec("update webhooks set leased_until = now() - interval '1 minute'")
			current := w.lease(old.ID)
			var err error
			switch result {
			case "delivered":
				err = w.s.WebhookDelivered(w.ctx, old, msg, nil)
			case "failed":
				err = w.s.WebhookFailed(w.ctx, old, "HTTP 500", time.Minute)
			case "quiet":
				err = w.s.WebhookQuiet(w.ctx, old, msg)
			}
			if err != nil {
				t.Fatal(err)
			}
			if w.cursor(a) >= msg || w.id("select count(*) from webhooks where leased_until > now() and failures = 0") != 1 {
				t.Fatal("an earlier worker changed the current lease or cursor")
			}
			if err := w.s.WebhookDelivered(w.ctx, current, msg, nil); err != nil || w.cursor(a) != msg {
				t.Fatalf("current worker could not acknowledge the message: %v", err)
			}
		})
	}
}
