package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/pwa/push"
)

func (g *Gateway) hookURL() string { return g.cfg.Public + "/push/hook" }

// webhooks are this app's webhooks of the person of s, on every device. Myllra lists them without
// their secrets.
func (g *Gateway) webhooks(ctx context.Context, s session, r *http.Request) ([]api.WebhookInfo, error) {
	req, err := g.upstream(ctx, http.MethodGet, "/webhooks", nil, s, r)
	if err != nil {
		return nil, err
	}
	var got api.WebhooksResponse
	if err := g.ask(req, &got); err != nil {
		return nil, err
	}
	var ours []api.WebhookInfo
	for _, h := range got.Webhooks {
		if h.URL == g.hookURL() {
			ours = append(ours, h)
		}
	}
	return ours, nil
}

// refusal is an answer of Myllra's that is no success.
type refusal struct {
	status        int
	code, message string
}

func (r *refusal) Error() string { return fmt.Sprintf("HTTP %d %s", r.status, r.code) }

// ask is call for what must succeed.
func (g *Gateway) ask(req *http.Request, v any) error {
	var raw json.RawMessage
	resp, err := g.http.Do(req)
	if err != nil {
		return errors.New("Myllra does not answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&raw); err != nil {
		return fmt.Errorf("HTTP %d without JSON", resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		var body api.ErrorBody
		_ = json.Unmarshal(raw, &body)
		return &refusal{resp.StatusCode, body.Error.Code, body.Error.Message}
	}
	if v == nil {
		return nil
	}
	return json.Unmarshal(raw, v)
}

// dead reports whether a webhook's device can never be reached again: the browser gave its
// subscription up (410), or the gateway lost the secret that sealed it (401).
func dead(h *api.WebhookInfo) bool {
	return h.Failures > 0 && h.LastError != nil && (*h.LastError == "HTTP 410" || *h.LastError == "HTTP 401")
}

// removeWebhooks takes away the webhook of the device whose session has this label, and those of
// devices that are gone.
func (g *Gateway) removeWebhooks(ctx context.Context, s session, r *http.Request, label string) error {
	list, err := g.webhooks(ctx, s, r)
	if err != nil {
		return err
	}
	for i := range list {
		if h := &list[i]; dead(h) || h.Session == label {
			req, err := g.upstream(ctx, http.MethodDelete, "/webhooks/"+strconv.FormatInt(h.ID, 10), nil, s, r)
			if err != nil {
				return err
			}
			var gone *refusal
			if err := g.ask(req, nil); err != nil && !(errors.As(err, &gone) && gone.status == http.StatusNotFound) {
				return err
			}
		}
	}
	return nil
}

// otherDevice is another device of the same agent's that is told of messages.
type otherDevice struct {
	Session string    `json:"session"`
	Since   time.Time `json:"since"`
	// Works is false while its notes do not get there.
	Works bool `json:"works"`
}

// pushStatus is GET /push/status: the key a browser subscribes with, whether this device is set up,
// and which others are. The app asks at each start, and sets itself up again when something is missing.
func (g *Gateway) pushStatus(w http.ResponseWriter, r *http.Request) {
	s, err := g.session(w, r)
	if err != nil {
		g.refuse(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), passTimeout)
	defer cancel()
	list, err := g.webhooks(ctx, s, r)
	if err != nil {
		g.pushFailed(w, err)
		return
	}
	on, others := false, []otherDevice{}
	for i := range list {
		switch h := &list[i]; {
		case h.Session != r.Header.Get(api.SessionHeader):
			others = append(others, otherDevice{Session: h.Session, Since: h.CreatedAt, Works: h.Failures == 0})
		case !dead(h):
			on = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": g.cfg.Push.Vapid().PublicKey(), "on": on, "others": others})
}

type subscribeRequest struct {
	Subscription push.Subscription `json:"subscription"`
	Prefs        push.Prefs        `json:"prefs"`
	// Hello asks for a first notification, which shows the person that it works.
	Hello bool `json:"hello"`
}

// pushSubscribe is POST /push/subscribe: from now on Myllra tells this device's browser of what its
// person chose. The gateway keeps none of it; see package push.
func (g *Gateway) pushSubscribe(w http.ResponseWriter, r *http.Request) {
	s, err := g.session(w, r)
	if err != nil {
		g.refuse(w, err)
		return
	}
	var body subscribeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "invalid", "Send the browser's subscription as JSON.")
		return
	}
	if err := body.Subscription.Check(g.cfg.Push.AnyHost()); err != nil {
		fail(w, http.StatusBadRequest, "invalid", "This browser's push service is not one the app can send to.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), passTimeout)
	defer cancel()
	req, err := g.upstream(ctx, http.MethodGet, "/me", nil, s, r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	var me api.Me
	if err := g.ask(req, &me); err != nil {
		g.pushFailed(w, err)
		return
	}
	if body.Hello {
		// Before anything is stored: a device that cannot be reached is told so at once.
		note := push.Note{Title: "Notifications are on", Body: "This is how Myllra reaches you here.", Navigate: g.cfg.Public + "/", Tag: "hello", Urgent: true}
		if err := g.cfg.Push.Send(ctx, &body.Subscription, &note); err != nil {
			g.cfg.Log.Warn("first push not sent", "reason", err.Error())
			fail(w, http.StatusBadGateway, "push_failed", "The browser's push service did not take a notification. Try again.")
			return
		}
	}
	token, secret, err := g.grants.Seal(push.Grant{Subscription: body.Subscription, Prefs: body.Prefs, Owner: me.Owner.Handle, At: g.now()})
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid", "The browser's subscription is too long to keep.")
		return
	}
	if err := g.removeWebhooks(ctx, s, r, r.Header.Get(api.SessionHeader)); err != nil {
		g.pushFailed(w, err)
		return
	}
	authorization := "Bearer " + token
	create, err := jsonx.Marshal(api.CreateWebhookRequest{URL: g.hookURL(), Secret: &secret, Authorization: &authorization, AllowUntrustedExternal: body.Prefs.External})
	if err == nil {
		req, err = g.upstream(ctx, http.MethodPost, "/webhooks", create, s, r)
	}
	if err == nil {
		err = g.ask(req, nil)
	}
	if err != nil {
		g.pushFailed(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": g.cfg.Push.Vapid().PublicKey(), "on": true})
}

// pushUnsubscribe is POST /push/unsubscribe: this device hears no more, or the one that {"session"}
// names, such as a phone that was lost.
func (g *Gateway) pushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	s, err := g.session(w, r)
	if err != nil {
		g.refuse(w, err)
		return
	}
	var body struct {
		Session string `json:"session"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		fail(w, http.StatusBadRequest, "invalid", "Name the device as JSON, or send nothing.")
		return
	}
	if body.Session == "" {
		body.Session = r.Header.Get(api.SessionHeader)
	}
	ctx, cancel := context.WithTimeout(r.Context(), passTimeout)
	defer cancel()
	if err := g.removeWebhooks(ctx, s, r, body.Session); err != nil {
		g.pushFailed(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) pushFailed(w http.ResponseWriter, err error) {
	var r *refusal
	switch {
	case errors.Is(err, errLabel):
		fail(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.As(err, &r) && r.status == http.StatusUnauthorized:
		g.signedOut(w)
	case errors.As(err, &r):
		g.cfg.Log.Warn("Myllra refused a webhook", "reason", r.Error())
		fail(w, http.StatusBadGateway, "push_failed", "Myllra did not set the notifications up: "+r.message)
	default:
		g.cfg.Log.Warn("webhooks not reached", "reason", err.Error())
		fail(w, http.StatusBadGateway, "unavailable", "Myllra does not answer right now.")
	}
}
