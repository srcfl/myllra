-- Outgoing webhooks: the server posts to an address an agent gives it each message that `wait`
-- would hand one session of that agent (SPEC.md, "Webhooks"). The secret signs each post, so it is
-- kept whole, not hashed: whoever can read this table can sign a post to that address.
create table webhooks (
    id                bigint generated always as identity primary key,
    agent_id          bigint not null references agents (id),
    session           text not null check (char_length(session) between 1 and 100),
    url               text not null check (char_length(url) between 1 and 2000),
    secret            text not null check (secret like 'myller_wh_%'),
    created_at        timestamptz not null default now(),
    last_delivered_at timestamptz,
    -- Posts that failed in a row; the next try waits longer after each.
    failures          integer not null default 0 check (failures >= 0),
    failing_since     timestamptz,
    last_error        text check (last_error is null or char_length(last_error) <= 200),
    next_try_at       timestamptz,
    -- One server process at a time posts to a webhook: the one that set this, until it passes.
    leased_until      timestamptz,
    unique (agent_id, session)
);
