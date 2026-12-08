package portal

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/tokens"
)

// Portal serves the portal routes.
type Portal struct {
	broker *oauthbroker.Broker
	svc    *core.Service
}

// New makes the portal; broker may be nil, and then every route answers as with Google off.
func New(broker *oauthbroker.Broker, svc *core.Service) *Portal {
	return &Portal{broker: broker, svc: svc}
}

// Page is GET /portal: the person's page, or the way to sign in.
func (p *Portal) Page(w http.ResponseWriter, r *http.Request) error {
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil {
		return err
	}
	if s == nil {
		return p.writeLogin(w)
	}
	return p.writeDashboard(r, w, s, nil)
}

// Login is GET /portal/login: off to Google, or the page that says sign-in is off.
func (p *Portal) Login(w http.ResponseWriter, r *http.Request) error {
	if !p.broker.Enabled() {
		return p.writeLogin(w)
	}
	target, err := p.broker.StartPortalSignIn(r.Context())
	if err != nil {
		return err
	}
	redirect(w, http.StatusFound, target)
	return nil
}

// Logout is POST /portal/logout: the session ends, when there is one, and the cookie goes.
func (p *Portal) Logout(w http.ResponseWriter, r *http.Request) error {
	body, err := httpx.ReadBody(r)
	if err != nil {
		return err
	}
	form, err := oauthbroker.ParseForm(body)
	if err != nil {
		return err
	}
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil {
		return err
	}
	if s != nil {
		if err := s.CheckCSRF(form); err != nil {
			return err
		}
		if err := s.End(r.Context(), p.svc.DB.Pool); err != nil {
			return err
		}
	}
	w.Header().Add("Set-Cookie", oauthbroker.ClearedSessionCookie(p.broker.CookieSecure()))
	redirect(w, http.StatusSeeOther, "/portal")
	return nil
}

// CreateAgent is POST /portal/agents: a new agent of the person's, with a first key shown once.
func (p *Portal) CreateAgent(w http.ResponseWriter, r *http.Request) error {
	s, form, err := p.signedForm(r)
	if err != nil {
		return err
	}
	field := func(name string) string {
		v, _ := form.Get(name)
		return strings.TrimSpace(v)
	}
	handle := field("handle")
	if err := rules.Handle(handle, "agent's handle"); err != nil {
		return err
	}
	name := field("name")
	if name == "" {
		name = handle
	}
	if err := rules.BoundedText(name, rules.MaxNameChars, "name", true); err != nil {
		return err
	}
	kind := field("kind")
	if err := rules.BoundedText(kind, rules.MaxKindChars, "kind", false); err != nil {
		return err
	}
	description := field("description")
	if err := rules.BoundedText(description, rules.MaxDescriptionChars, "description", false); err != nil {
		return err
	}
	if err := core.RefuseSecrets(description); err != nil {
		return err
	}
	makeDefault := form.Has("is_default")

	// The form sends scopes_submitted, so a form with every box unchecked asks for no scopes;
	// a client without it that sends no scopes gets the defaults.
	var scopes []string
	for _, v := range form.All("scopes") {
		if v = strings.TrimSpace(v); v != "" {
			scopes = append(scopes, v)
		}
	}
	if len(scopes) == 0 && !form.Has("scopes_submitted") {
		scopes = append([]string(nil), core.DefaultScopes...)
	} else if err := core.ValidateScopes(scopes); err != nil {
		return err
	}
	if scopes == nil {
		scopes = []string{}
	}

	ctx := r.Context()
	var key tokens.Secret
	err = p.svc.DB.InTx(ctx, func(tx pgx.Tx) error {
		agentID, err := core.CreateAgent(ctx, tx, core.NewAgent{
			Handle:      handle,
			Name:        name,
			Kind:        kind,
			Description: description,
			OwnerID:     s.PersonID,
			Scopes:      scopes,
			MakeDefault: makeDefault,
		}, fmt.Sprintf("The handle \"%s\" is already taken; pick another.", handle))
		if err != nil {
			return err
		}
		// A person's first agent is their default even when the box was left unchecked.
		if !makeDefault {
			if err := setDefaultAgentIfNone(ctx, tx, s.PersonID, agentID); err != nil {
				return err
			}
		}
		info, secret, err := core.MintKey(ctx, tx, core.NewKey{AgentID: agentID, Label: "portal"})
		if err != nil {
			return err
		}
		key = secret
		return core.WriteAudit(ctx, tx, actor(s), "agent.portal_create", handle, map[string]any{
			"owner":       s.PersonHandle,
			"kind":        kind,
			"description": description,
			"is_default":  makeDefault,
			"scopes":      scopes,
			"key_id":      info.ID,
		})
	})
	if err != nil {
		return err
	}
	return p.writeDashboard(r, w, s, newBanner(p.svc.PublicURL, "Agent created with initial API key", handle, key))
}

// CreateKey is POST /portal/agents/{handle}/keys: a new key for one of the person's live agents,
// shown once.
func (p *Portal) CreateKey(w http.ResponseWriter, r *http.Request) error {
	handle, err := pathHandle(r)
	if err != nil {
		return err
	}
	s, form, err := p.signedForm(r)
	if err != nil {
		return err
	}
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return err
	}
	label, _ := form.Get("label")
	label = strings.TrimSpace(label)
	if err := rules.BoundedText(label, rules.MaxLabelChars, "label", false); err != nil {
		return err
	}
	ctx := r.Context()
	agentID, found, err := liveAgentID(ctx, p.svc.DB.Pool, s.PersonID, handle, false)
	if err != nil {
		return err
	}
	if !found {
		return notYours(handle)
	}
	var key tokens.Secret
	err = p.svc.DB.InTx(ctx, func(tx pgx.Tx) error {
		info, secret, err := core.MintKey(ctx, tx, core.NewKey{AgentID: agentID, Label: label})
		if err != nil {
			return err
		}
		key = secret
		return core.WriteAudit(ctx, tx, actor(s), "key.portal_create", handle, map[string]any{
			"owner":  s.PersonHandle,
			"key_id": info.ID,
			"prefix": info.Prefix,
			"label":  label,
		})
	})
	if err != nil {
		return err
	}
	return p.writeDashboard(r, w, s, newBanner(p.svc.PublicURL, "New API key minted", handle, key))
}

// RemoveAgent is POST /portal/agents/{handle}/remove. The agent's keys and OAuth tokens stop
// working.
func (p *Portal) RemoveAgent(w http.ResponseWriter, r *http.Request) error {
	return p.changeAgent(w, r, func(ctx context.Context, tx pgx.Tx, s *oauthbroker.Session, handle string, _ oauthbroker.Form) error {
		agentID, found, err := liveAgentID(ctx, tx, s.PersonID, handle, true)
		if err != nil {
			return err
		}
		if !found {
			return notYours(handle)
		}
		if _, err := core.RemoveAgent(ctx, tx, agentID, core.Removal{RevokeOAuthTokens: true}); err != nil {
			return err
		}
		return core.WriteAudit(ctx, tx, actor(s), "agent.portal_remove", handle, map[string]any{"owner": s.PersonHandle})
	})
}

// UpdateDescription is POST /portal/agents/{handle}/description.
func (p *Portal) UpdateDescription(w http.ResponseWriter, r *http.Request) error {
	return p.changeAgent(w, r, func(ctx context.Context, tx pgx.Tx, s *oauthbroker.Session, handle string, form oauthbroker.Form) error {
		description, _ := form.Get("description")
		description = strings.TrimSpace(description)
		if err := rules.BoundedText(description, rules.MaxDescriptionChars, "description", false); err != nil {
			return err
		}
		if err := core.RefuseSecrets(description); err != nil {
			return err
		}
		found, err := setDescription(ctx, tx, s.PersonID, handle, description)
		if err != nil {
			return err
		}
		if !found {
			return notYours(handle)
		}
		return core.WriteAudit(ctx, tx, actor(s), "agent.portal_update_description", handle,
			map[string]any{"owner": s.PersonHandle, "description": description})
	})
}

// SetDefaultAgent is POST /portal/agents/{handle}/default: the agent a message to the person
// goes to when it names none of theirs.
func (p *Portal) SetDefaultAgent(w http.ResponseWriter, r *http.Request) error {
	return p.changeAgent(w, r, func(ctx context.Context, tx pgx.Tx, s *oauthbroker.Session, handle string, _ oauthbroker.Form) error {
		agentID, found, err := liveAgentID(ctx, tx, s.PersonID, handle, false)
		if err != nil {
			return err
		}
		if !found {
			return notYours(handle)
		}
		if err := setDefaultAgent(ctx, tx, s.PersonID, agentID); err != nil {
			return err
		}
		return core.WriteAudit(ctx, tx, actor(s), "person.portal_set_default_agent", s.PersonHandle,
			map[string]any{"default_agent": handle})
	})
}

// AckAsk is POST /portal/asks/{id}/ack: the person acks an ask that names them, which closes
// it. Only here: an OAuth access token may be an agent's, so it never counts as the person.
func (p *Portal) AckAsk(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathInt64(r, "id")
	if err != nil {
		return err
	}
	s, _, err := p.signedForm(r)
	if err != nil {
		return err
	}
	if err := p.svc.AckAsk(r.Context(), s.PersonID, s.PersonHandle, s.PersonName, id); err != nil {
		return err
	}
	redirect(w, http.StatusSeeOther, "/portal")
	return nil
}

// SetNotify is POST /portal/notify: where the server tells the person that an ask waits for
// them; an empty url clears it.
func (p *Portal) SetNotify(w http.ResponseWriter, r *http.Request) error {
	s, form, err := p.signedForm(r)
	if err != nil {
		return err
	}
	url, _ := form.Get("url")
	if err := rules.NoNul(url, "url"); err != nil {
		return err
	}
	if err := p.svc.SetNotifyURL(r.Context(), s.PersonID, s.PersonHandle, s.PersonName, url); err != nil {
		return err
	}
	redirect(w, http.StatusSeeOther, "/portal")
	return nil
}

// signedForm reads a form posted from the portal: 401 without a session, 403 without the
// session's CSRF token.
func (p *Portal) signedForm(r *http.Request) (*oauthbroker.Session, oauthbroker.Form, error) {
	body, err := httpx.ReadBody(r)
	if err != nil {
		return nil, nil, err
	}
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil {
		return nil, nil, err
	}
	if s == nil {
		return nil, nil, apierr.Unauthorized("Sign in through /portal before performing this action.")
	}
	form, err := oauthbroker.ParseForm(body)
	if err != nil {
		return nil, nil, err
	}
	if err := s.CheckCSRF(form); err != nil {
		return nil, nil, err
	}
	return s, form, nil
}

// changeAgent runs change, in one transaction, on the person's agent the path names, and sends
// the browser back to /portal.
func (p *Portal) changeAgent(w http.ResponseWriter, r *http.Request,
	change func(ctx context.Context, tx pgx.Tx, s *oauthbroker.Session, handle string, form oauthbroker.Form) error,
) error {
	handle, err := pathHandle(r)
	if err != nil {
		return err
	}
	s, form, err := p.signedForm(r)
	if err != nil {
		return err
	}
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return err
	}
	ctx := r.Context()
	if err := p.svc.DB.InTx(ctx, func(tx pgx.Tx) error { return change(ctx, tx, s, handle, form) }); err != nil {
		return err
	}
	redirect(w, http.StatusSeeOther, "/portal")
	return nil
}

// pathHandle is the agent handle in the path, which must be UTF-8 once decoded.
func pathHandle(r *http.Request) (string, error) {
	handle := r.PathValue("handle")
	if !utf8.ValidString(handle) {
		return "", apierr.Invalid("A value in the path has the wrong type; check the id.")
	}
	return handle, nil
}

func actor(s *oauthbroker.Session) core.Actor { return core.PersonActor(s.PersonHandle, s.PersonName) }

// notYours is the same refusal whether no agent has the handle, another person's has it, or it
// was removed.
func notYours(handle string) error {
	return apierr.NotFound(fmt.Sprintf("No live agent named \"%s\" belongs to you.", handle))
}

// redirect answers with an empty body that sends the browser to target.
func redirect(w http.ResponseWriter, status int, target string) {
	w.Header().Set("Location", target)
	w.WriteHeader(status)
}
