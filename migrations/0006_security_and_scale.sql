-- Performance indexes, at-rest secret encryption support, key expiry, agent scopes,
-- restricted channels, and an append-only admin audit log.

-- 1. Performance indexes for open-ask lookups, mention matching, and active-session queries.
create index claims_done_message on claims (message_id) where done_at is not null;
create index messages_open_asks on messages (id) where ask and redacted_at is null;
create index messages_mention_agents_gin on messages using gin (mention_agents);
create index messages_mention_persons_gin on messages using gin (mention_persons);
create index messages_mention_skills_gin on messages using gin (mention_skills);
create index cursors_last_seen on cursors (last_seen_at);

-- 2. Allow encrypted webhook secrets ('enc:v1:...') alongside legacy plaintext secrets.
alter table webhooks drop constraint webhooks_secret_check;
alter table webhooks add constraint webhooks_secret_check
    check (secret like 'myller_wh_%' or secret like 'enc:v1:%');

-- 3. Optional expiry for agent API keys.
alter table agent_keys add column expires_at timestamptz;

-- 4. Least-privilege scopes per agent and restricted team channels.
alter table agents add column scopes text[] not null default '{read,write,hooks,channels}';

alter table channels add column restricted boolean not null default false;

create table channel_members (
    channel_id bigint not null references channels (id),
    agent_id   bigint not null references agents (id),
    created_at timestamptz not null default now(),
    primary key (channel_id, agent_id)
);
create index channel_members_agent on channel_members (agent_id);

-- Shared visibility check used by channel lookup, message access, delivery, and open asks.
create function agent_can_see_channel(
    for_agent     bigint,
    for_owner     bigint,
    ch_id         bigint,
    ch_kind       text,
    ch_owner      bigint,
    ch_restricted boolean
) returns boolean
    language sql stable
    return (ch_kind = 'own' and ch_owner = for_owner)
        or (ch_kind = 'team'
            and (not ch_restricted
                 or exists (select 1 from channel_members cm
                             where cm.channel_id = ch_id and cm.agent_id = for_agent)));

-- 5. Append-only audit log for admin actions.
create table audit_log (
    id         bigint generated always as identity primary key,
    action     text not null,
    target     text not null,
    detail     jsonb not null default '{}',
    created_at timestamptz not null default now()
);

create function audit_log_append_only() returns trigger language plpgsql as $$
begin
    raise exception 'audit_log is append-only';
end $$;

create trigger audit_log_append_only before update or delete on audit_log
    for each row execute function audit_log_append_only();
