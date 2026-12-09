-- Which clients use an agent, so the server can say when more than one shares it (SPEC.md,
-- "Shared agents"). client_sessions keeps one MCP client name per (agent, session), and /mcp
-- keeps no MCP session, so two MCP clients on one agent write over each other's name in the
-- session `default`. Here each name an agent's MCP clients give in `initialize` has a row of its
-- own: `client` is the name as names are compared (its letters and digits, in lower case),
-- `name` the name as it was last given, cleaned like the client diagnostics, and
-- `oauth_client_id` the Google sign-in app the client last came through, null for a key or an
-- external OAuth token. Only rows seen in the last day count; no key, token or address is kept.

create table agent_clients (
    agent_id        bigint not null references agents (id),
    client          text not null check (char_length(client) between 1 and 100),
    name            text not null check (char_length(name) between 1 and 100),
    oauth_client_id text references oauth_clients (client_id) on delete set null,
    first_seen_at   timestamptz not null default now(),
    last_seen_at    timestamptz not null default now(),
    primary key (agent_id, client)
);
create index agent_clients_oauth_client on agent_clients (oauth_client_id)
    where oauth_client_id is not null;

-- The Google sign-in apps that hold a grant for an agent: of each token family at most one token
-- is not revoked, so this stays small however often the apps renew.
create index oauth_tokens_agent_live on oauth_tokens (agent_id, created_at) where revoked_at is null;
