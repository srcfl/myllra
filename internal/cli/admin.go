package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/render"
)

// myllra admin: people, agents, keys and redaction, with the admin token (src/cli/admin.rs).

// keySaveNote is how the agent saves a key it is given, for the note beside a new key.
const keySaveNote = "myllra login --url URL (the key on standard input)."

// adminClient is a client with the admin token. The token comes only from MYLLRA_ADMIN_TOKEN.
func adminClient(r *cmdenv.Run) (*client.Client, error) {
	target, err := client.AdminTarget(r.URL, r.Env)
	if err != nil {
		return nil, err
	}
	c, err := client.New(target.URL, target.Token, client.Session(r.Session, r.Env))
	if err != nil {
		return nil, err
	}
	return c.URLFrom(target.URLFrom), nil
}

// expiresAt is when something that lasts secs from now runs out; nil for no end.
func expiresAt(secs *uint64) *time.Time {
	if secs == nil {
		return nil
	}
	now := time.Now()
	at := time.Unix(now.Unix()+int64(min(*secs, 1<<62)), int64(now.Nanosecond())).UTC()
	return &at
}

// scopes is the scopes a command names, or nil for the server's default when it names none.
func scopes(list []string) *[]string {
	if len(list) == 0 {
		return nil
	}
	return &list
}

// Admin is myllra admin.
func Admin(ctx context.Context, r *cmdenv.Run, a AdminArgs) (cmdenv.Outcome, error) {
	c, err := adminClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	switch strings.Join(a.Path, " ") {
	case "person add":
		request := &api.CreatePersonRequest{Handle: a.Handle, Name: deref(a.Name), Email: nonEmpty(a.Email),
			PartnerOrg: nonEmpty(a.PartnerOrg)}
		reply, err := c.AdminCreatePerson(ctx, request)
		return ShowReply(r, reply, err, func(v *api.PersonResponse) string {
			return fmt.Sprintf("made person %s (%s)\n", render.CleanLine(v.Person.Handle), render.CleanLine(v.Person.Name))
		})
	case "person list":
		reply, err := c.AdminPersons(ctx)
		return ShowReply(r, reply, err, func(who *api.Who) string { return render.Persons(who.Persons) })
	case "person default-agent":
		reply, err := c.AdminSetDefaultAgent(ctx, a.Person, &api.SetDefaultAgentRequest{Agent: a.Agent})
		return ShowReply(r, reply, err, func(v *api.PersonResponse) string {
			return fmt.Sprintf("default agent for %s is now %s\n", render.CleanLine(v.Person.Handle), defaultAgent(&v.Person))
		})
	case "person merge":
		request := &api.MergePersonRequest{Into: a.Into, DefaultAgent: nonEmpty(a.DefaultAgent)}
		reply, err := c.AdminMergePerson(ctx, a.From, request)
		return ShowReply(r, reply, err, func(v *api.MergePersonResponse) string {
			return fmt.Sprintf("merged %s into %s (moved %d agent(s), default: %s)\n", render.CleanLine(v.MergedFrom),
				render.CleanLine(v.Person.Handle), len(v.MovedAgents), defaultAgent(&v.Person))
		})
	case "agent add":
		var isDefault *bool
		if a.IsDefault {
			isDefault = &a.IsDefault
		}
		request := &api.CreateAgentRequest{Handle: a.Handle, Owner: a.Owner, Name: nonEmpty(a.Name),
			Kind: nonEmpty(a.Kind), Description: nonEmpty(a.Description), IsDefault: isDefault,
			Scopes: scopes(a.Scopes), ExpiresAt: expiresAt(a.ExpiresIn)}
		reply, err := c.AdminCreateAgent(ctx, request)
		return ShowReply(r, reply, err, func(v *api.AgentResponse) string {
			return fmt.Sprintf("made agent %s for %s\n", render.CleanLine(v.Agent.Handle), render.CleanLine(v.Agent.Owner))
		})
	case "agent rm":
		return showDone(r, c.AdminRemoveAgent(ctx, a.Handle),
			fmt.Sprintf("removed agent %s and revoked its keys\n", render.CleanLine(a.Handle)))
	case "key add":
		request := &api.CreateKeyRequest{Label: nonEmpty(a.Label), ExpiresAt: expiresAt(a.ExpiresIn)}
		reply, err := c.AdminCreateKey(ctx, a.Agent, request)
		return showOnce(r, reply, err, func(v *api.KeyResponse) (string, string, error) {
			if v.Secret == nil {
				return "", "", cmdenv.Failf("the server made key %d but sent no secret", v.Key.ID)
			}
			return *v.Secret, fmt.Sprintf("Made key %d for %s. It is below and is shown only this once. "+
				"The agent saves it with: %s", v.Key.ID, render.CleanLine(v.Key.Agent), keySaveNote), nil
		})
	case "key list":
		reply, err := c.AdminKeys(ctx, a.Agent)
		return ShowReply(r, reply, err, func(v *api.KeysResponse) string { return render.Keys(v.Keys) })
	case "key revoke":
		return showDone(r, c.AdminRevokeKey(ctx, a.ID), fmt.Sprintf("revoked key %d\n", a.ID))
	case "channel rm":
		return showDone(r, c.AdminRemoveChannel(ctx, a.Channel), "removed #"+render.CleanLine(a.Channel)+"\n")
	case "channel retention":
		var reply client.Reply[api.FileRetentionResponse]
		var err error
		switch {
		case a.Default:
			reply, err = c.AdminResetFileRetention(ctx, a.Channel)
		case a.Days != nil:
			reply, err = c.AdminSetFileRetention(ctx, a.Channel, &api.SetFileRetentionRequest{Days: *a.Days})
		default:
			return cmdenv.Done, cmdenv.Failf("give DAYS (0 keeps files for good), or --default for the server's retention")
		}
		return ShowReply(r, reply, err, func(v *api.FileRetentionResponse) string { return render.FileRetention(&v.Retention) })
	case "file rm":
		reply, err := c.AdminRemoveFile(ctx, a.ID)
		return ShowReply(r, reply, err, func(v *api.AttachmentResponse) string {
			return fmt.Sprintf("removed file %d (%s)\n", v.Attachment.ID, render.CleanLine(v.Attachment.Name))
		})
	case "redact":
		return showDone(r, c.AdminRedact(ctx, a.ID), fmt.Sprintf("redacted %d\n", a.ID))
	case "release-lease":
		return showDone(r, c.AdminReleaseLease(ctx, a.ID), fmt.Sprintf("released lease %d\n", a.ID))
	case "sessions":
		reply, err := c.AdminSessions(ctx, &api.AdminSessionsQuery{Agent: a.SessionAgent, Limit: a.Limit})
		return ShowReply(r, reply, err, render.AdminSessions)
	case "audit verify":
		return auditVerify(ctx, r, c)
	case "audit":
		reply, err := c.AdminAudit(ctx, &api.AuditQuery{Actor: a.Actor})
		return ShowReply(r, reply, err, render.AuditEntries)
	}
	return cmdenv.Done, notACommand(append([]string{"admin"}, a.Path...)...)
}

// defaultAgent is a person's default agent, or - when they have none.
func defaultAgent(p *api.PersonInfo) string {
	if p.DefaultAgent == nil {
		return "-"
	}
	return render.CleanLine(*p.DefaultAgent)
}

// auditVerify prints where the audit chain stands, and fails when it breaks, so that a script
// sees the break in the exit code.
func auditVerify(ctx context.Context, r *cmdenv.Run, c *client.Client) (cmdenv.Outcome, error) {
	reply, err := c.AdminAuditVerify(ctx)
	if err != nil {
		return cmdenv.Done, err
	}
	if r.JSON {
		err = r.EmitJSON(reply.Body)
	} else {
		err = r.Emit(render.AuditVerify(&reply.Value))
	}
	if err != nil {
		return cmdenv.Done, err
	}
	if b := reply.Value.Broken; b != nil {
		return cmdenv.Done, cmdenv.Failf("the audit log's hash chain breaks at seq %d (id %d)", b.Seq, b.ID)
	}
	return cmdenv.Done, nil
}
