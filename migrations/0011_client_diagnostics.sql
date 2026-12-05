-- What each session of an agent says about the client it runs: the User-Agent, the MCP clientInfo
-- from `initialize`, and, for the local bridge, its version and adapters. One row per
-- (agent, session), the same pair a cursor is kept for. Every text is cut and cleaned before it is
-- stored, since the client sends it. No key, token or address of the caller is kept here.

create table client_sessions (
    agent_id           bigint not null references agents (id),
    session            text not null check (char_length(session) <= 100),
    -- The key the session last called with; null for an OAuth token, which is no key.
    key_id             bigint references agent_keys (id),
    user_agent         text check (user_agent is null or char_length(user_agent) <= 200),
    mcp_client_name    text check (mcp_client_name is null or char_length(mcp_client_name) <= 100),
    mcp_client_version text check (mcp_client_version is null or char_length(mcp_client_version) <= 64),
    bridge_version     text check (bridge_version is null or char_length(bridge_version) <= 64),
    bridge_adapter     text check (bridge_adapter is null or char_length(bridge_adapter) <= 64),
    first_seen_at      timestamptz not null default now(),
    last_seen_at       timestamptz not null default now(),
    primary key (agent_id, session)
);
create index client_sessions_last_seen on client_sessions (last_seen_at desc);
create index client_sessions_key on client_sessions (key_id) where key_id is not null;
