package core_test

import (
	"testing"

	"github.com/srcfl/myllra/internal/api"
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
