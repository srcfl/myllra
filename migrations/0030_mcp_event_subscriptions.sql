create table mcp_event_subscriptions (
    id text primary key,
    agent_id bigint not null references agents(id) on delete cascade,
    owner_id bigint not null references persons(id) on delete cascade,
    client_id text not null references oauth_clients(client_id) on delete cascade,
    family_id text not null,
    callback_url text not null,
    signing_secret text not null,
    expires_at timestamptz not null,
    cursor bigint not null,
    failures integer not null default 0 check (failures >= 0),
    retry_at timestamptz not null default 'epoch',
    lease_until timestamptz not null default 'epoch',
    generation bigint not null default 1
);
create index mcp_event_subscriptions_due on mcp_event_subscriptions(retry_at, lease_until, expires_at);
