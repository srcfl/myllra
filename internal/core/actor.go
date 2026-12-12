package core

// Who did it (src/server/actor.rs): the actor every audit_log entry names, and the one place
// entries are written.
//
// An entry says what happened (action, target, detail) and who did it:
//
//   - admin_token: the operator, who showed the admin token. Only that is recorded, under the
//     fixed label admin-token, plus the client it came from. Never the token, never an address.
//   - agent: an agent that showed a key or an OAuth access token. Its handle, its name, the
//     session it speaks from and the client that session reported (see diagnostics.go).
//   - person: a person in their own browser, signed in with Google (the portal and the sign-in
//     itself). Their handle and name.
//   - system: the server itself when a lease or file expires.
//
// Entries from before migration 0016 have no actor at all; they read as unknown.
//
// Every text is cleaned and cut by CleanText before it is stored, and one that looks like a key
// or token is dropped whole. No IP address is read anywhere in this file.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
)

// The longest each actor field may be, in characters (migration 0016).
const (
	maxActorIDChars      = 100
	maxActorNameChars    = 100
	maxActorSessionChars = 100
	maxActorClientChars  = 200
)

// AdminTokenActor is the operator behind the admin token; client is what the request said about
// itself (auth.ClientFromHeaders).
func AdminTokenActor(client *string) Actor {
	label := AdminTokenLabel
	return Actor{kind: ActorAdminToken, id: &label, client: client}
}

// AgentActor is the agent behind c; its client is looked up from client_sessions when the entry
// is written.
func AgentActor(c *Caller) Actor {
	agentID, session := c.AgentID, c.Session
	return Actor{
		kind:       ActorAgent,
		agentID:    &agentID,
		rawSession: &session,
		id:         cleaned(c.Handle, maxActorIDChars),
		name:       cleaned(c.Name, maxActorNameChars),
		session:    cleaned(c.Session, maxActorSessionChars),
	}
}

// PersonActor is a person in the portal or at Google sign-in.
func PersonActor(handle, name string) Actor {
	return Actor{
		kind: ActorPerson,
		id:   cleaned(handle, maxActorIDChars),
		name: cleaned(name, maxActorNameChars),
	}
}

// SystemActor is the server itself when a lease or file expires.
func SystemActor() Actor { return Actor{kind: ActorSystem} }

// DescribeClient is one line for what a client reported: the command line's version
// (myllra/0.7.1) and the MCP client (Claude Code/2.1), joined by " · "; else the User-Agent. Nil
// when it said nothing, or when what it said looks like a key or token.
func DescribeClient(userAgent, mcpName, mcpVersion, bridgeVersion *string) *string {
	var parts []string
	if v := CLIVersion(userAgent, bridgeVersion); v != nil {
		parts = append(parts, "myllra/"+*v)
	}
	if mcpName != nil {
		if mcpVersion != nil {
			parts = append(parts, *mcpName+"/"+*mcpVersion)
		} else {
			parts = append(parts, *mcpName)
		}
	}
	if len(parts) == 0 && userAgent != nil {
		parts = append(parts, *userAgent)
	}
	return cleaned(strings.Join(parts, " · "), maxActorClientChars)
}

const sessionClientSQL = `select user_agent, mcp_client_name, mcp_client_version, bridge_version
           from client_sessions
          where agent_id = $1 and session = $2`

const insertAuditSQL = `insert into audit_log
             (action, target, detail,
              actor_type, actor_id, actor_name, actor_session, actor_client)
         values ($1, $2, $3, $4, $5, $6, $7, $8)`

// sessionClient is what the agent's session has said about its client (client_sessions,
// merged over the session's calls); nil when it has said nothing yet.
func sessionClient(ctx context.Context, q db.Querier, agentID int64, session string) (*string, error) {
	var userAgent, mcpName, mcpVersion, bridgeVersion *string
	err := q.QueryRow(ctx, sessionClientSQL, agentID, session).
		Scan(&userAgent, &mcpName, &mcpVersion, &bridgeVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return DescribeClient(userAgent, mcpName, mcpVersion, bridgeVersion), nil
}

// WriteAudit appends one entry to the audit log naming actor; the hash chain's trigger takes
// it from there (migration 0016). detail is written as serde_json would write it
// (jsonx.MarshalSorted); a map[string]any or a jsonx.Value is the usual shape. Run it on the
// transaction of the change it records, so that the two commit together.
func WriteAudit(ctx context.Context, q db.Querier, actor Actor, action, target string, detail any) error {
	client := actor.client
	if client == nil && actor.agentID != nil && actor.rawSession != nil {
		described, err := sessionClient(ctx, q, *actor.agentID, *actor.rawSession)
		if err != nil {
			return fmt.Errorf("read the client of the audit entry's session: %w", err)
		}
		client = described
	}
	body, err := jsonx.MarshalSorted(detail)
	if err != nil {
		return fmt.Errorf("write the audit entry's detail: %w", err)
	}
	// The detail goes as text, so pgx hands Postgres the bytes as they are in either protocol.
	_, err = q.Exec(ctx, insertAuditSQL,
		action, target, string(body), actor.kind, actor.id, actor.name, actor.session, client)
	if err != nil {
		return fmt.Errorf("write the audit entry: %w", err)
	}
	return nil
}

// systemEntry is one entry in a batch of the same action by the server.
type systemEntry struct {
	Target string `json:"target"`
	Detail any    `json:"detail"`
}

// Keep each JSON parameter bounded even for a whole channel or a backlog of
// lapsed leases. The chain trigger still links one row per entry in input order.
func writeSystemEntries(ctx context.Context, tx pgx.Tx, action string, entries []systemEntry) error {
	for batch := range slices.Chunk(entries, 100) {
		body, err := jsonx.MarshalSorted(batch)
		if err != nil {
			return fmt.Errorf("write audit details: %w", err)
		}
		_, err = tx.Exec(ctx, `insert into audit_log (action, target, detail, actor_type)
          select $1, entry->>'target', entry->'detail', $2
            from jsonb_array_elements($3::jsonb) with ordinality as batch(entry, pos)
           order by pos`, action, ActorSystem, string(body))
		if err != nil {
			return fmt.Errorf("write audit entries: %w", err)
		}
	}
	return nil
}
