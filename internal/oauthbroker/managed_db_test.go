package oauthbroker_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestManagedOAuthClientLifecycle(t *testing.T) {
	r := newRetention(t)
	const callback = "https://chatgpt.com/connector/oauth/staging"
	cfg := oauthbroker.Config{ClientID: "google-test-client", PublicURL: testkit.PublicURL, AuthURL: oauthbroker.DefaultAuthURL, ManagedClientID: "known-plugin-client", ManagedRedirectURI: callback}
	b, err := oauthbroker.New(cfg, core.New(core.Deps{DB: r.db}))
	if err != nil {
		t.Fatal(err)
	}
	run := func(b *oauthbroker.Broker, id, uri string) (int, string) {
		q := url.Values{"client_id": {id}, "redirect_uri": {uri}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {strings.Repeat("a", 43)}}
		w := httptest.NewRecorder()
		if err := b.Authorize(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil)); err != nil {
			t.Fatal(err)
		}
		return w.Code, w.Body.String()
	}
	if status, body := run(b, cfg.ManagedClientID, callback+"/wrong"); status != 400 || !strings.Contains(body, "invalid_redirect_uri") {
		t.Fatalf("wrong callback: %d %s", status, body)
	}
	if status, body := run(b, "unknown", callback); status != 400 || !strings.Contains(body, "invalid_client") {
		t.Fatalf("unknown client: %d %s", status, body)
	}
	if status, body := run(b, cfg.ManagedClientID, callback); status != 302 {
		t.Fatalf("managed client before Google: %d %s", status, body)
	}
	r.exec(t, "update oauth_clients set created_at=$2 where client_id=$1", cfg.ManagedClientID, r.ago(48*time.Hour))
	r.client(t, "unused-dynamic", r.ago(48*time.Hour), nil)
	if n := r.purge(t, oauthbroker.PurgeBatch); n.Clients != 1 {
		t.Fatalf("purged %+v, wanted only the unused dynamic client", n)
	}
	if status, body := run(b, cfg.ManagedClientID, callback); status != 302 {
		t.Fatalf("managed client after purge: %d %s", status, body)
	}
	cfg.ManagedClientID, cfg.ManagedRedirectURI = "", ""
	disabled, err := oauthbroker.New(cfg, core.New(core.Deps{DB: r.db}))
	if err != nil {
		t.Fatal(err)
	}
	if status, body := run(disabled, "known-plugin-client", callback); status != 400 || !strings.Contains(body, "invalid_client") {
		t.Fatalf("disabled client: %d %s", status, body)
	}
}
