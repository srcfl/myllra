package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/render"
)

// myllra agent: a person's default agent, or an agent with the agents scope, managing that
// person's own agents (src/cli/agents.rs). The key is the caller's agent key, not the admin
// token.

// OwnedAgents is myllra agent.
func OwnedAgents(ctx context.Context, r *cmdenv.Run, a OwnedAgentArgs) (cmdenv.Outcome, error) {
	c, err := AgentClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	switch strings.Join(a.Path, " ") {
	case "list":
		reply, err := c.ListOwnedAgents(ctx)
		return ShowReply(r, reply, err, func(v *api.AgentsResponse) string { return ownedAgents(v.Agents) })
	case "add":
		request := &api.CreateOwnedAgentRequest{Handle: a.Handle, Name: nonEmpty(a.Name), Kind: nonEmpty(a.Kind),
			Description: nonEmpty(a.Description), Scopes: scopes(a.Scopes), Label: nonEmpty(a.Label),
			ExpiresAt: expiresAt(a.ExpiresIn)}
		reply, err := c.CreateOwnedAgent(ctx, request)
		return showOnce(r, reply, err, func(v *api.CreatedOwnedAgentResponse) (string, string, error) {
			return v.Secret, fmt.Sprintf("Made agent %s for %s. Its key is below and is shown only this once. "+
				"The new agent saves it with: %s", render.CleanLine(v.Agent.Handle), render.CleanLine(v.Agent.Owner),
				keySaveNote), nil
		})
	case "describe":
		reply, err := c.UpdateOwnedAgent(ctx, a.Handle, &api.UpdateOwnedAgentRequest{Description: new(deref(a.Description))})
		return ShowReply(r, reply, err, describedText)
	case "update":
		if a.Name == nil && a.Kind == nil && a.Description == nil {
			return cmdenv.Done, cmdenv.Failf("say what to change: --name, --kind or --description")
		}
		request := &api.UpdateOwnedAgentRequest{Name: a.Name, Kind: a.Kind, Description: a.Description}
		reply, err := c.UpdateOwnedAgent(ctx, a.Handle, request)
		return ShowReply(r, reply, err, func(v *api.AgentResponse) string { return "updated " + ownedAgents([]api.AgentInfo{v.Agent}) })
	case "rm":
		return showDone(r, c.RemoveOwnedAgent(ctx, a.Handle),
			fmt.Sprintf("removed %s; its keys and OAuth tokens no longer work\n", render.CleanLine(a.Handle)))
	case "default":
		reply, err := c.SetOwnedDefaultAgent(ctx, a.Handle)
		return ShowReply(r, reply, err, func(v *api.AgentResponse) string {
			return fmt.Sprintf("%s is now the default agent of %s\n", render.CleanLine(v.Agent.Handle), render.CleanLine(v.Agent.Owner))
		})
	case "key add":
		request := &api.CreateKeyRequest{Label: nonEmpty(a.Label), ExpiresAt: expiresAt(a.ExpiresIn)}
		reply, err := c.CreateOwnedKey(ctx, a.Agent, request)
		return showOnce(r, reply, err, func(v *api.KeyResponse) (string, string, error) {
			if v.Secret == nil {
				return "", "", cmdenv.Failf("the server made key %d but sent no secret", v.Key.ID)
			}
			return *v.Secret, fmt.Sprintf("Made a key for %s. It is below and is shown only this once. "+
				"The agent saves it with: %s", render.CleanLine(a.Agent), keySaveNote), nil
		})
	case "key list":
		reply, err := c.OwnedKeys(ctx, a.Agent)
		return ShowReply(r, reply, err, func(v *api.KeysResponse) string { return render.Keys(v.Keys) })
	case "key revoke":
		return showDone(r, c.RevokeOwnedKey(ctx, a.Agent, a.ID),
			fmt.Sprintf("revoked key %d of %s\n", a.ID, render.CleanLine(a.Agent)))
	}
	return cmdenv.Done, notACommand(append([]string{"agent"}, a.Path...)...)
}

// ownedAgents is what myllra agent list prints: each agent with its description and scopes
// under it.
func ownedAgents(agents []api.AgentInfo) string {
	if len(agents) == 0 {
		return "no agents\n"
	}
	var out strings.Builder
	for _, agent := range agents {
		def := ""
		if agent.IsDefault {
			def = " default"
		}
		fmt.Fprintf(&out, "%s (%s)%s %s\n", render.CleanLine(agent.Handle), render.CleanLine(agent.Name), def,
			render.CleanLine(agent.Kind))
		if agent.Description != "" {
			fmt.Fprintf(&out, "  %s\n", render.CleanLine(agent.Description))
		}
		if len(agent.Scopes) > 0 {
			// The Rust build printed scopes as they came. Here they pass through CleanLine like
			// every other text from the server, which changes nothing for a scope the server knows.
			names := make([]string, len(agent.Scopes))
			for i, scope := range agent.Scopes {
				names[i] = render.CleanLine(scope)
			}
			fmt.Fprintf(&out, "  scopes: %s\n", strings.Join(names, ", "))
		}
	}
	return out.String()
}
