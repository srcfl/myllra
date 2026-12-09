package core

// Which clients use an agent, and whether more than one shares it (SPEC.md, "Shared agents").
// Each tool a person runs should be an agent of its own, but a Google sign-in can put two apps
// on one agent, and then what one posts reads as the other's. The server cannot stop that; it
// says so, in who, in the answer to a post and on the page where a person picks an agent.
//
// An agent's clients, over the last day, are the MCP clients that sent initialize as it, by
// their clientInfo name (agent_clients), and the Google sign-in apps that got or renewed a token
// for it, by the name they registered with. An MCP client that came through an app is that app.
// The command line and the bridge give no MCP name, and the command line's own sign-in is left
// out, so using myllra beside an MCP client never makes an agent shared.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
)

// CLIAppName is the name myllra login --oauth registers its client under. Its tokens are the
// command line's, which makes no agent shared.
const CLIAppName = "myllra-cli"

// unnamedApp stands for a Google sign-in app that registered with no name (or one that is not
// shown); all such apps are one client.
const unnamedApp = "an app with no name"

// ClientUse is one client that used an agent in the last day: Key is its name as names are
// compared (ClientKey), Name the name as shown.
type ClientUse struct {
	Key  string
	Name string
}

// ClientKey is a client's name as names are compared: its letters and digits, in lower case, so
// "Claude Code" and "claude-code" are one client. A name with neither is compared whole, in
// lower case. At most MaxClientNameChars characters.
func ClientKey(name string) string {
	key := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
	if key == "" {
		key = strings.ToLower(name)
	}
	return firstChars(key, MaxClientNameChars)
}

// AppClient is a Google sign-in app as a client of an agent, from the name it registered with:
// that name, cleaned as the client diagnostics are; the app with no name when nothing of it can
// be shown. ok is false for the command line's own app, which is no client here.
func AppClient(registered string) (use ClientUse, ok bool) {
	if strings.TrimSpace(registered) == CLIAppName {
		return ClientUse{}, false
	}
	if name, shown := CleanText(registered, MaxClientNameChars); shown {
		return ClientUse{Key: ClientKey(name), Name: name}, true
	}
	return ClientUse{Name: unnamedApp}, true
}

const (
	// agentMCPClientsSQL is the MCP client names the agents' clients gave in the last day, each
	// with the app it last came through, if that app is still registered.
	agentMCPClientsSQL = `select ac.agent_id, ac.name, oc.client_id, oc.client_name
           from agent_clients ac
           left join oauth_clients oc on oc.client_id = ac.oauth_client_id
          where ac.agent_id = any($1) and ac.last_seen_at > now() - interval '24 hours'`

	// agentAppsSQL is the Google sign-in apps that got or renewed a token for the agents in the
	// last day and still hold it: a token not revoked, whose refresh token has not run out.
	agentAppsSQL = `select distinct t.agent_id, c.client_id, c.client_name
           from oauth_tokens t
           join oauth_clients c on c.client_id = t.client_id
          where t.agent_id = any($1) and t.revoked_at is null
            and t.created_at > now() - interval '24 hours'
            and t.refresh_expires_at > now()`
)

// AgentClients gives, for each of these agents that some client used in the last day, those
// clients, each once, by name without regard to case. Run on q, so it can share a caller's
// connection or transaction.
func AgentClients(ctx context.Context, q db.Querier, agentIDs []int64) (map[int64][]ClientUse, error) {
	out := map[int64][]ClientUse{}
	if len(agentIDs) == 0 {
		return out, nil
	}
	type agentApp struct {
		agentID int64
		app     string
	}
	byAgent := map[int64]map[string]string{}
	add := func(agentID int64, use ClientUse) {
		if byAgent[agentID] == nil {
			byAgent[agentID] = map[string]string{}
		}
		if _, held := byAgent[agentID][use.Key]; !held {
			byAgent[agentID][use.Key] = use.Name
		}
	}
	// An app with no name to show is shown by the MCP name its clients gave instead, and counts
	// as that MCP client.
	namedBy := map[agentApp]string{}

	var agentID int64
	var name string
	var appID, appName *string
	rows, _ := q.Query(ctx, agentMCPClientsSQL, agentIDs)
	if _, err := pgx.ForEachRow(rows, []any{&agentID, &name, &appID, &appName}, func() error {
		if appID == nil {
			add(agentID, ClientUse{Key: ClientKey(name), Name: name})
			return nil
		}
		app, ok := AppClient(*appName)
		switch {
		case !ok:
		case app.Key == "":
			namedBy[agentApp{agentID, *appID}] = name
			add(agentID, ClientUse{Key: ClientKey(name), Name: name})
		default:
			add(agentID, app)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list the MCP clients of agents: %w", err)
	}

	var registered string
	var clientID string
	rows, _ = q.Query(ctx, agentAppsSQL, agentIDs)
	if _, err := pgx.ForEachRow(rows, []any{&agentID, &clientID, &registered}, func() error {
		app, ok := AppClient(registered)
		if !ok {
			return nil
		}
		if app.Key == "" {
			if _, named := namedBy[agentApp{agentID, clientID}]; named {
				return nil
			}
		}
		add(agentID, app)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list the sign-in apps of agents: %w", err)
	}

	for agentID, clients := range byAgent {
		list := make([]ClientUse, 0, len(clients))
		for key, name := range clients {
			list = append(list, ClientUse{Key: key, Name: name})
		}
		slices.SortFunc(list, func(a, b ClientUse) int {
			if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
				return c
			}
			return strings.Compare(a.Key, b.Key)
		})
		out[agentID] = list
	}
	return out, nil
}

// SharedBy is the names of an agent's clients when there is more than one, else nil: an
// agent's shared_by_clients.
func SharedBy(clients []ClientUse) []string {
	if len(clients) < 2 {
		return nil
	}
	names := make([]string, len(clients))
	for i, c := range clients {
		names[i] = c.Name
	}
	return names
}

// SharedWarning is what the answer to a post says when the agent handle that posted is shared
// by the clients names.
func SharedWarning(handle string, names []string) string {
	return fmt.Sprintf("Agent %s is used by more than one client (%s), so no one can tell which "+
		"of them wrote this. Each tool should have an agent of its own: ask your person for one.",
		handle, strings.Join(names, ", "))
}
