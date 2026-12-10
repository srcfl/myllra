package oauthbroker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/rules"
)

// mcpAgentDescription is what the agent a first sign-in makes says about itself.
const mcpAgentDescription = "Default personal MCP agent"

// maxHandleBase is how long the part of a handle taken from an e-mail address may be, leaving
// room for "-mcp" within the 32 characters of a handle.
const maxHandleBase = 27

// checkGoogleClaims checks the claims of a verified id_token: issuer, audience, nonce, time,
// a verified e-mail address in an allowed domain. It returns the person Google vouched for.
func checkGoogleClaims(payload jsonx.Value, cfg *Config, nonce string, now time.Time) (*googleIdentity, error) {
	claims, ok := payload.AsObject()
	if !ok {
		return nil, badRequest("invalid_grant", "id_token payload must be a JSON object.")
	}
	str := func(name string) (string, bool) { return claims[name].AsString() }

	iss, ok := str("iss")
	if !ok {
		return nil, badRequest("invalid_grant", "id_token missing iss claim.")
	}
	if strings.TrimRight(iss, "/") != strings.TrimRight(cfg.IssuerURL, "/") {
		return nil, badRequest("invalid_grant", "id_token issuer does not match.")
	}

	aud, ok := claims["aud"]
	if !ok {
		return nil, badRequest("invalid_grant", "id_token missing aud claim.")
	}
	audOK := false
	if s, isString := aud.AsString(); isString {
		audOK = s == cfg.ClientID
	} else if list, isList := aud.AsArray(); isList {
		contains := slices.ContainsFunc(list, func(v jsonx.Value) bool {
			s, isString := v.AsString()
			return isString && s == cfg.ClientID
		})
		azp, hasAzp := str("azp")
		audOK = contains && (!hasAzp || azp == cfg.ClientID)
	}
	if !audOK {
		return nil, badRequest("invalid_grant", "id_token audience does not match.")
	}

	gotNonce, ok := str("nonce")
	if !ok {
		return nil, badRequest("invalid_grant", "id_token missing nonce.")
	}
	if !equalSecret(gotNonce, nonce) {
		return nil, badRequest("invalid_grant", "id_token nonce does not match.")
	}

	secs := now.Unix()
	skew := int64(clockSkew / time.Second)
	exp, ok := claims["exp"].AsI64()
	if !ok {
		return nil, badRequest("invalid_grant", "id_token missing exp claim.")
	}
	if secs-skew >= exp {
		return nil, badRequest("invalid_grant", "id_token has expired.")
	}
	if nbf, ok := claims["nbf"].AsI64(); ok && secs+skew < nbf {
		return nil, badRequest("invalid_grant", "id_token is not valid yet.")
	}

	if verified, ok := claims["email_verified"].AsBool(); !ok || !verified {
		return nil, forbidden("access_denied", "Google account e-mail is not verified.")
	}
	email, _ := str("email")
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, forbidden("access_denied", "Google id_token is missing an email claim.")
	}
	if msg, ok := checkCleanText(email, rules.MaxEmailChars, "email"); !ok {
		return nil, forbidden("access_denied", msg)
	}
	if _, ok := extoauth.EmailDomain(email); !ok {
		return nil, forbidden("access_denied", "Google id_token email address is malformed.")
	}
	if err := extoauth.CheckEmailDomain(email, cfg.AllowedDomains); err != nil {
		var e *apierr.Error
		if errors.As(err, &e) {
			return nil, fromAPIError(e)
		}
		return nil, err
	}

	identity := &googleIdentity{email: email}
	if name, ok := str("name"); ok {
		name = strings.TrimSpace(name)
		if name != "" && !strings.ContainsFunc(name, unicode.IsControl) {
			identity.name = &name
		}
	}
	return identity, nil
}

// want is which agent a sign-in asks for. The zero value is none: the portal signs a person in,
// not an agent.
type want struct {
	// any: the client named no agent.
	any bool
	// named is the agent the client named (requested_agent).
	named string
	// confirm: the person sees the agent, named or the one they would get, picked on the page
	// and presses Continue before any code is issued, since the code goes to a client that is
	// not the CLI, and anyone may register one (isCLIRedirect).
	confirm bool
}

// pick is the page where the person picks an agent: more than one to pick from and none named,
// one named that they are to confirm (named, picked to begin with), or the one they would get,
// for a client that is not the CLI.
type pick struct {
	agents []choiceAgent
	named  *string
}

// signedIn is a sign-in Google vouched for: the person, and the agent they got (with how) or
// are to pick. A portal sign-in has neither.
type signedIn struct {
	personID     int64
	personHandle string
	// personName is the person's name as Myllra has it, which the audit log and the page use
	// for them.
	personName string
	agent      *agentRef
	via        string
	pick       *pick
}

// actor is the person, as every audit entry of a sign-in names them: the same name whether the
// agent was named, picked or given.
func (s *signedIn) actor() core.Actor { return core.PersonActor(s.personHandle, s.personName) }

// notHostPerson is the refusal for a person of a partner organisation, at the callback and at
// the page alike.
func notHostPerson() *oauthError {
	return forbidden("access_denied", "Google Workspace sign-in is only available to host-organisation persons.")
}

// noSuchAgent is the refusal for an agent that may not be picked. The same words whether no agent
// has the handle, another person's agent has it, or it was removed or ran out, so it tells no
// one whether another person's agent goes by that name.
func noSuchAgent(handle string) *oauthError {
	return forbidden("access_denied", fmt.Sprintf(
		"No live agent named \"%s\" belongs to you; sign in again and pick one of your own.", handle))
}

func mcpHandle(personHandle string) string { return personHandle + "-mcp" }

// signIn finds or makes the person Google vouched for, and the agent w asks for. One
// transaction: a sign-in refused here, such as one that names an agent the person does not
// have, leaves nothing behind.
func (b *Broker) signIn(ctx context.Context, id *googleIdentity, w want) (*signedIn, error) {
	var in *signedIn
	err := b.db().InTx(ctx, func(tx pgx.Tx) error {
		var err error
		in, err = b.signInTx(ctx, tx, id, w)
		return err
	})
	if err != nil {
		return nil, err
	}
	return in, nil
}

func (b *Broker) signInTx(ctx context.Context, tx pgx.Tx, id *googleIdentity, w want) (*signedIn, error) {
	if err := db.XactLock(ctx, tx, db.HandlesLock); err != nil {
		return nil, err
	}
	email := strings.TrimSpace(id.email)
	p, err := personByEmail(ctx, tx, email)
	if err != nil {
		return nil, err
	}
	if p == nil && len(b.cfg.AllowedDomains) > 0 {
		// A person an admin made before they ever signed in, by the handle their address would
		// get, takes the address now.
		if p, err = unclaimedPerson(ctx, tx, baseHandleFromEmail(id.email)); err != nil {
			return nil, err
		}
		if p != nil {
			if err := setPersonEmail(ctx, tx, p.id, email); err != nil {
				return nil, err
			}
			if err := core.WriteAudit(ctx, tx, core.PersonActor(p.handle, p.name), "person.claim_email", p.handle,
				map[string]any{"email": email, "source": "google_oauth"}); err != nil {
				return nil, err
			}
		}
	}

	in := &signedIn{}
	switch {
	case p != nil && p.removed:
		return nil, forbidden("access_denied", "This person account has been removed.")
	case p != nil && p.partnerOrgID != nil:
		return nil, notHostPerson()
	case p != nil:
		in.personID, in.personHandle, in.personName = p.id, p.handle, p.name
	case !b.cfg.AutoProvision:
		return nil, forbidden("access_denied", "No Myllra person has this e-mail address and auto-provisioning is off.")
	default:
		if err := b.provisionPerson(ctx, tx, id, in); err != nil {
			return nil, err
		}
	}

	actor := in.actor()
	switch {
	case w.named != "":
		agent, err := b.requestedAgent(ctx, tx, actor, in, w.named)
		if err != nil {
			return nil, err
		}
		if w.confirm {
			// Shown even when it is the person's only agent: the page is where they see which
			// app, going back where, is to act as it.
			agents, err := selectableAgents(ctx, tx, in.personID)
			if err != nil {
				return nil, err
			}
			in.pick = &pick{agents: agents, named: &agent.handle}
		} else {
			in.agent, in.via = agent, viaRequested
		}
	case w.any:
		agents, err := selectableAgents(ctx, tx, in.personID)
		if err != nil {
			return nil, err
		}
		if len(agents) > 1 {
			in.pick = &pick{agents: agents}
			break
		}
		// Nothing to pick: the same agent as before there were picks.
		agent, err := b.mcpOrOldestAgent(ctx, tx, actor, in)
		if err != nil {
			return nil, err
		}
		if !w.confirm {
			in.agent, in.via = agent, viaDefault
			break
		}
		// Still the page, with that agent picked to begin with (preselected): the code is for a
		// client anyone may have registered, so the person sees which app, going back where, is
		// to act as it. Read again, since the agent may have just been made.
		if agents, err = selectableAgents(ctx, tx, in.personID); err != nil {
			return nil, err
		}
		in.pick = &pick{agents: agents}
	}
	return in, nil
}

// provisionPerson makes the person Google vouched for, with a free handle from their address.
func (b *Broker) provisionPerson(ctx context.Context, tx pgx.Tx, id *googleIdentity, in *signedIn) error {
	handle, err := pickFreeHandle(ctx, tx, id.email)
	if err != nil {
		return err
	}
	name := handle
	if id.name != nil {
		name = firstChars(*id.name, rules.MaxNameChars)
	}
	email := strings.TrimSpace(id.email)
	conflict := "Could not provision person due to concurrent handle/email conflict."
	personID, err := core.CreatePerson(ctx, tx, core.NewPerson{Handle: handle, Name: name, Email: &email}, conflict)
	if err != nil {
		var e *apierr.Error
		if db.IsUniqueViolation(err) || errors.As(err, &e) && e.Status == http.StatusConflict {
			return badRequest("invalid_request", conflict)
		}
		return err
	}
	if err := core.WriteAudit(ctx, tx, core.PersonActor(handle, name), "person.auto_provision", handle,
		map[string]any{"email": email, "name": name, "source": "google_oauth"}); err != nil {
		return err
	}
	in.personID, in.personHandle, in.personName = personID, handle, name
	return nil
}

// requestedAgent is the agent a client named with requested_agent, by its handle or by an alias
// it has from a rename. The person's own <handle>-mcp is found even after a rename, and made
// first, as a sign-in without a choice would make it, when that is the one named and it is
// missing. Anything else the person does not have is refused, never swapped for another agent,
// and the refusal goes back to the client before any page is shown.
func (b *Broker) requestedAgent(ctx context.Context, tx pgx.Tx, actor core.Actor, in *signedIn, requested string) (*agentRef, error) {
	found, err := ownedLiveAgent(ctx, tx, in.personID, requested)
	if err != nil || found != nil {
		return found, err
	}
	if requested == mcpHandle(in.personHandle) {
		if found, err := ownedMCPAgent(ctx, tx, in.personID, requested); err != nil || found != nil {
			return found, err
		}
		if b.cfg.AutoProvision {
			made, err := provisionMCPAgent(ctx, tx, actor, in.personID, in.personHandle)
			if err != nil || made != nil {
				return made, err
			}
		}
	}
	return nil, noSuchAgent(requested).forClient()
}

// mcpOrOldestAgent is the agent a sign-in gets when it names none and there is nothing to pick:
// the person's <handle>-mcp, made when it is missing and auto-provisioning is on, else their
// oldest live agent. A -mcp that was renamed is found by the handle it had. A -mcp that was
// removed or has run out keeps its handle, so it is not made again: the sign-in then gets the
// oldest live agent, as it did for a removed one before there were picks.
func (b *Broker) mcpOrOldestAgent(ctx context.Context, tx pgx.Tx, actor core.Actor, in *signedIn) (*agentRef, error) {
	found, err := ownedMCPAgent(ctx, tx, in.personID, mcpHandle(in.personHandle))
	if err != nil || found != nil {
		return found, err
	}
	if b.cfg.AutoProvision {
		made, err := provisionMCPAgent(ctx, tx, actor, in.personID, in.personHandle)
		if err != nil || made != nil {
			return made, err
		}
	}
	oldest, err := oldestLiveAgent(ctx, tx, in.personID)
	if err != nil {
		return nil, err
	}
	if oldest == nil {
		return nil, forbidden("access_denied", fmt.Sprintf("No live agent exists for %s.", in.personHandle))
	}
	return oldest, nil
}

// provisionMCPAgent makes the person's <handle>-mcp agent, when that handle fits and no one has
// it or had it; nil otherwise. So a -mcp that was renamed is never made again.
func provisionMCPAgent(ctx context.Context, tx pgx.Tx, actor core.Actor, personID int64, personHandle string) (*agentRef, error) {
	handle := mcpHandle(personHandle)
	if !mentions.IsHandle(handle) {
		return nil, nil
	}
	taken, err := handleTaken(ctx, tx, handle)
	if err != nil || taken {
		return nil, err
	}
	scopes := slices.Clone(core.DefaultScopes)
	id, err := core.CreateAgent(ctx, tx, core.NewAgent{
		Handle:      handle,
		Name:        handle,
		Kind:        "mcp",
		Description: mcpAgentDescription,
		OwnerID:     personID,
		Scopes:      scopes,
	}, fmt.Sprintf("The handle \"%s\" is already taken; pick another.", handle))
	if err != nil {
		return nil, err
	}
	if err := setDefaultAgentIfNone(ctx, tx, personID, id); err != nil {
		return nil, err
	}
	err = core.WriteAudit(ctx, tx, actor, "agent.auto_provision", handle, map[string]any{
		"owner":       personHandle,
		"kind":        "mcp",
		"description": mcpAgentDescription,
		"scopes":      scopes,
		"source":      "google_oauth",
	})
	if err != nil {
		return nil, err
	}
	return &agentRef{id: id, handle: handle}, nil
}

// pickFreeHandle is the first free handle from an e-mail address: its base, else the base with
// -2, -3, ... (shortened to fit).
func pickFreeHandle(ctx context.Context, q db.Querier, email string) (string, error) {
	base := baseHandleFromEmail(email)
	for idx := 0; idx < 1000; idx++ {
		candidate := base
		if idx > 0 {
			suffix := fmt.Sprintf("-%d", idx+1)
			prefix := strings.TrimRight(firstChars(base, max(0, maxHandleBase-len(suffix))), "-")
			if prefix == "" {
				prefix = "user"
			}
			candidate = prefix + suffix
		}
		if !mentions.IsHandle(candidate) {
			continue
		}
		taken, err := handleTaken(ctx, q, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", serverError("Could not allocate a free handle for this user.")
}

// baseHandleFromEmail is the handle an e-mail address suggests: its local part in a-z and 0-9,
// anything else as one '-', at most 27 characters; "user" when nothing is left.
func baseHandleFromEmail(email string) string {
	local, _, found := strings.Cut(strings.TrimSpace(email), "@")
	if !found {
		local = "user"
	}
	var out []byte
	prevDash := false
	for _, r := range local {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out = append(out, byte(r))
			prevDash = false
		case !prevDash && len(out) > 0:
			out = append(out, '-')
			prevDash = true
		}
		if len(out) >= maxHandleBase {
			break
		}
	}
	trimmed := strings.Trim(string(out), "-")
	if trimmed == "" || !mentions.IsHandle(trimmed) {
		return "user"
	}
	return trimmed
}
