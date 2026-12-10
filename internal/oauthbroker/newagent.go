package oauthbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/rules"
)

// The picker's last option: make a new agent for the app that is signing in, and give it the
// code, in one post. The agent is the signed-in person's, made by the same rules as the portal's
// "Add a named agent" (core.CleanAgentFields, core.CreateAgent), with the default scopes and no
// key: the app signs in with OAuth.

// newAgentChoice is the value of the picker's radio for the new agent. It is no handle (a handle
// starts with a letter or a digit), so it cannot be taken for one of the person's agents.
const newAgentChoice = "+new"

// newAgentFields is what the picker's "new agent" fields hold.
type newAgentFields struct {
	Handle, Name, Kind string
}

// newAgentAgain is a try to make an agent that was refused for what the person typed: the page
// comes back with the fields as they were, and the refusal.
type newAgentAgain struct {
	fields newAgentFields
	err    *apierr.Error
}

// minutesLeft is d in whole minutes, rounded up, and at least one: what the page says it still
// works for.
func minutesLeft(d time.Duration) int {
	return max(1, int((d+time.Minute-1)/time.Minute))
}

// chooseNew is the pick "a new agent for this app" of POST /oauth/choose. The agent is made for
// the person the choice was offered to (never one the form names, as it names none), in the
// transaction that writes the code. A handle that does not fit or is taken, or text that is too
// long, shows the page again with what was typed, under a new one-time id that runs out when the
// first one would have: trying again does not buy more time. Anything else is refused as for
// any pick.
func (b *Broker) chooseNew(ctx context.Context, w http.ResponseWriter, c *choice, p *person, form Form) error {
	get := func(name string) string { v, _ := form.Get(name); return v }
	typed := newAgentFields{Handle: get("new_handle"), Name: get("new_name"), Kind: get("new_kind")}
	fields, err := core.CleanAgentFields(typed.Handle, typed.Name, typed.Kind, "")
	if err == nil {
		actor := core.PersonActor(p.handle, p.name)
		err = b.issueCode(ctx, w, &c.grant, actor, c.personID, viaCreated, http.StatusSeeOther,
			func(tx pgx.Tx) (agentRef, error) { return makeAppAgent(ctx, tx, actor, p, c.clientID, fields) })
	}
	var refused *apierr.Error
	if !errors.As(err, &refused) || (refused.Status != http.StatusBadRequest && refused.Status != http.StatusConflict) {
		return err
	}
	agents, err := selectableAgents(ctx, b.db().Pool, c.personID)
	if err != nil {
		return err
	}
	return b.showChoice(ctx, w, &c.grant, c.personID, p.handle, p.name, agents, nil, c.expiresAt,
		&newAgentAgain{fields: typed, err: refused})
}

// makeAppAgent makes the agent inside tx: the person's, with the default scopes, their default
// when they have none, and an audit entry (agent.oauth_create).
func makeAppAgent(ctx context.Context, tx pgx.Tx, actor core.Actor, p *person, clientID string, f core.AgentFields) (agentRef, error) {
	scopes := slices.Clone(core.DefaultScopes)
	id, err := core.CreateAgent(ctx, tx, core.NewAgent{
		Handle:        f.Handle,
		Name:          f.Name,
		Kind:          f.Kind,
		OwnerID:       p.id,
		Scopes:        scopes,
		DefaultIfNone: true,
	}, fmt.Sprintf("The handle \"%s\" is already taken; pick another.", f.Handle))
	if err != nil {
		return agentRef{}, err
	}
	err = core.WriteAudit(ctx, tx, actor, "agent.oauth_create", f.Handle, map[string]any{
		"owner":     p.handle,
		"kind":      f.Kind,
		"scopes":    scopes,
		"client_id": clientID,
	})
	return agentRef{id: id, handle: f.Handle}, err
}

// suggestNewAgent is what the "new agent" fields start with, from the app's name: the handle
// <person>-<app> (with -2, -3, ... when taken), the app's name as the display name, and the app
// as the kind. A field that cannot be made is left empty for the person to fill in.
func suggestNewAgent(ctx context.Context, q db.Querier, personHandle, app string) (newAgentFields, error) {
	var f newAgentFields
	slug := appSlug(app)
	if name, shown := core.CleanText(app, rules.MaxNameChars); shown {
		f.Name = name
	}
	if len([]rune(slug)) <= rules.MaxKindChars {
		f.Kind = slug
	}
	if slug == "" {
		slug = "app"
	}
	base := personHandle + "-" + slug
	for i := 1; i <= 9; i++ {
		candidate := base
		if i > 1 {
			suffix := fmt.Sprintf("-%d", i)
			candidate = strings.TrimRight(firstChars(base, 32-len(suffix)), "-") + suffix
		}
		candidate = strings.TrimRight(firstChars(candidate, 32), "-")
		if !mentions.IsHandle(candidate) {
			break
		}
		taken, err := handleTaken(ctx, q, candidate)
		if err != nil {
			return f, err
		}
		if !taken {
			f.Handle = candidate
			break
		}
	}
	return f, nil
}

// appSlug is an app's name as part of a handle: its ASCII letters and digits, in lower case,
// and "-" between the words; at most 20 characters.
func appSlug(app string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(app) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		default:
			dash = true
		}
	}
	return strings.TrimRight(firstChars(b.String(), 20), "-")
}
