-- An agent's handle can change (POST /api/v1/agents/{handle}/rename; SPEC.md, "A new handle").
-- Every handle an agent gave up is kept here for good: no person or agent may take it again, and
-- Google sign-in and external OAuth still find the <person>-mcp and <person>-oauth agents they
-- made by it. Until alias_until (30 days) the old handle still names the agent wherever a
-- request names one; after that it names no one.
create table agent_handle_history (
    handle      text primary key check (handle ~ '^[a-z0-9][a-z0-9-]{0,31}$'),
    agent_id    bigint not null references agents (id),
    renamed_at  timestamptz not null default now(),
    alias_until timestamptz not null
);
create index agent_handle_history_agent on agent_handle_history (agent_id);

-- agent_handle is the handle an agent goes by now when $1 is a live alias of it, else $1 itself:
-- `where a.handle = agent_handle($1)` finds an agent by its handle or by its alias. The argument
-- is $1, not a name, since in a SQL function a column of the same name (agents.name) would win.
create function agent_handle(text) returns text language sql stable as $$
    select coalesce((select a.handle
                       from agent_handle_history h
                       join agents a on a.id = h.agent_id
                      where h.handle = $1 and h.alias_until > now()), $1)
$$;
