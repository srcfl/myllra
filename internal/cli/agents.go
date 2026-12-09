package cli

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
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
	case "rename":
		return renameOwnedAgent(ctx, r, c, a)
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

// renameOwnedAgent is myllra agent rename OLD NEW. Once the server has renamed the agent, the
// key this machine keeps for it in the config file moves from [agents.OLD] to [agents.NEW], so
// --agent NEW finds it; a file for another server, or one that already has [agents.NEW], is left
// as it is. A bridge's or a keeper's own config names the agent too: that is for whoever runs
// them to change, within the 30 days the old handle still works.
func renameOwnedAgent(ctx context.Context, r *cmdenv.Run, c *client.Client, a OwnedAgentArgs) (cmdenv.Outcome, error) {
	reply, err := c.RenameOwnedAgent(ctx, a.Handle, &api.RenameAgentRequest{Handle: a.NewHandle})
	if err != nil {
		return ShowReply(r, reply, err, func(*api.AgentResponse) string { return "" })
	}
	agent := reply.Value.Agent
	old, until := a.Handle, ""
	if len(agent.Aliases) > 0 {
		// Newest first: the handle it gave up just now, also when a.Handle was an older alias.
		old, until = agent.Aliases[0].Handle, " until "+render.Time(agent.Aliases[0].Until)
	}
	lines := []string{fmt.Sprintf("renamed %s to %s; %s still reaches it%s, and no one else can ever have it",
		render.CleanLine(old), render.CleanLine(agent.Handle), render.CleanLine(old), until)}
	note, configErr := renameInConfig(ctx, r, old, agent.Handle)
	if note != "" {
		lines = append(lines, note)
	}
	if named, err := client.ExpectedAgent(r.ActingAs, r.Env); err == nil && named != nil && *named == old {
		lines = append(lines, fmt.Sprintf("--agent or MYLLRA_AGENT names it %s: name it %s from now on",
			render.CleanLine(old), render.CleanLine(agent.Handle)))
	}
	if r.JSON {
		for _, line := range lines[1:] {
			r.Note(line)
		}
		_, err = ShowReply(r, reply, nil, func(*api.AgentResponse) string { return "" })
	} else {
		err = r.Emit(strings.Join(lines, "\n") + "\n")
	}
	if err == nil && configErr != nil {
		err = cmdenv.Failf("the agent is renamed, but its key in the config file is not: %s", configErr)
	}
	return cmdenv.Done, err
}

// renameInConfig moves the config file's [agents.old] to [agents.handle], under the lock a
// renewal and myllra login take, and says what it did; nothing when the file has no key for old.
func renameInConfig(ctx context.Context, r *cmdenv.Run, old, handle string) (string, error) {
	path, ok := client.ConfigPath(r.Env)
	if !ok {
		return "", nil
	}
	target, err := client.AgentTarget(&r.Global, r.Env)
	if err != nil {
		return "", err
	}
	unlock, err := client.LockConfig(ctx, path)
	if err != nil {
		return "", err
	}
	defer unlock()
	file, err := client.ReadFile(path)
	if err != nil {
		return "", err
	}
	entry, ok := file.Agents[old]
	switch {
	case !ok:
		return "", nil
	case file.URL != nil && *file.URL != "" && !client.SameServer(*file.URL, target.URL):
		return fmt.Sprintf("%s keeps [agents.%s] for %s, not for this server: left as it is",
			path, render.CleanLine(old), render.CleanLine(*file.URL)), nil
	}
	if _, taken := file.Agents[handle]; taken {
		return fmt.Sprintf("%s already has [agents.%s]: [agents.%s] left as it is", path,
			render.CleanLine(handle), render.CleanLine(old)), nil
	}
	file.Agents = maps.Clone(file.Agents)
	delete(file.Agents, old)
	file.Agents[handle] = entry
	if err := client.WriteFile(path, &file); err != nil {
		return "", cmdenv.Failf("could not write %s: %s", path, rustcompat.IOError(err))
	}
	return fmt.Sprintf("moved its key in %s from [agents.%s] to [agents.%s]", path,
		render.CleanLine(old), render.CleanLine(handle)), nil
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
