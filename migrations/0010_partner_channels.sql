-- Partner organisations, `partner:<org>` shared channels, outbound gate approval queue,
-- and inbound `untrusted_external` message marking.

-- 1. Partner organisations. Existing persons have partner_org_id IS NULL (the host org).
-- Each partner org owns a single shared channel named `partner:<slug>`.
create table partner_orgs (
    id              bigint generated always as identity primary key,
    slug            text not null unique check (slug ~ '^[a-z0-9][a-z0-9-]{0,31}$'),
    name            text not null check (name <> '' and char_length(name) <= 100),
    owner_id        bigint references persons (id),
    local_enabled   boolean not null default true,
    partner_enabled boolean not null default true,
    allowlist       jsonb not null default '{"allowed_topics":[],"allowed_fields":[],"allowed_objects":[]}',
    created_at      timestamptz not null default now(),
    updated_at      timestamptz not null default now()
);

alter table persons
    add column partner_org_id bigint references partner_orgs (id);

create index persons_partner_org on persons (partner_org_id) where partner_org_id is not null;

-- 2. Extend channels to support `kind = 'partner'` with names `partner:<slug>`.
alter table channels
    add column partner_org_id bigint references partner_orgs (id);

alter table channels drop constraint channels_name_check;
alter table channels drop constraint channels_kind_check;
alter table channels drop constraint channels_check;
alter table channels drop constraint channels_check1;

alter table channels add constraint channels_kind_check
    check (kind in ('team', 'own', 'partner'));

alter table channels add constraint channels_name_check
    check (
        (kind = 'team' and name ~ '^[a-z0-9][a-z0-9-]{0,39}$' and name <> 'own' and name not like 'own-%')
        or (kind = 'own' and name ~ '^own-[a-z0-9][a-z0-9-]{0,31}$')
        or (kind = 'partner' and name ~ '^partner:[a-z0-9][a-z0-9-]{0,31}$')
    );

alter table channels add constraint channels_own_owner_check
    check ((kind = 'own') = (owner_id is not null));

alter table channels add constraint channels_partner_org_check
    check ((kind = 'partner') = (partner_org_id is not null));

create unique index channels_one_partner_per_org on channels (partner_org_id) where kind = 'partner';

-- Update channel visibility:
--   * `own`: only the owner's agents.
--   * `team`: only host-org agents (partner_org_id is null), respecting `restricted`.
--   * `partner`: host-org agents and agents belonging to that exact partner org,
--     respecting `restricted`.
create or replace function agent_can_see_channel(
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
            and exists (select 1 from persons p
                         where p.id = for_owner and p.partner_org_id is null)
            and (not ch_restricted
                 or exists (select 1 from channel_members cm
                             where cm.channel_id = ch_id and cm.agent_id = for_agent)))
        or (ch_kind = 'partner'
            and exists (select 1 from persons p
                          join channels ch on ch.id = ch_id
                         where p.id = for_owner
                           and (p.partner_org_id is null
                                or p.partner_org_id = ch.partner_org_id))
            and (not ch_restricted
                 or exists (select 1 from channel_members cm
                             where cm.channel_id = ch_id and cm.agent_id = for_agent)));

-- 3. Mark inbound partner messages as `untrusted_external` on `messages`, keeping append-only rules.
alter table messages
    add column untrusted_external boolean not null default false;

create or replace function messages_append_only() returns trigger language plpgsql as $$
begin
    if tg_op = 'DELETE' then
        raise exception 'messages are append-only';
    end if;
    if new.id <> old.id
        or new.channel_id <> old.channel_id
        or new.agent_id is distinct from old.agent_id
        or new.hook_id is distinct from old.hook_id
        or new.session <> old.session
        or new.reply_to is distinct from old.reply_to
        or new.ask <> old.ask
        or new.mention_agents <> old.mention_agents
        or new.mention_persons <> old.mention_persons
        or new.mention_skills <> old.mention_skills
        or new.client_id is distinct from old.client_id
        or new.dedup_key is distinct from old.dedup_key
        or new.created_at <> old.created_at
        or new.untrusted_external <> old.untrusted_external
    then
        raise exception 'messages are append-only';
    end if;
    if old.redacted_at is not null then
        raise exception 'a redacted message stays as it is';
    end if;
    if new.redacted_at is null or new.text <> '' then
        raise exception 'the only change a message takes is a redaction that empties its text';
    end if;
    return new;
end $$;

-- 4. Outbound partner gate queue.
-- Outbound host messages to a partner channel enter here first and are NOT inserted into
-- `messages` (so they stay invisible to the partner side and preserve monotonic message IDs
-- and cursor semantics) until the gate auto-releases (green) or the owner releases/masks them.
create table partner_gate_queue (
    id                    bigint generated always as identity primary key,
    partner_org_id        bigint not null references partner_orgs (id),
    channel_id            bigint not null references channels (id),
    author_agent_id       bigint not null references agents (id),
    author_owner_id       bigint not null references persons (id),
    session               text not null default '' check (char_length(session) <= 100),
    reply_to              bigint references messages (id),
    ask                   boolean not null default false,
    client_id             text check (client_id is null or char_length(client_id) between 1 and 100),
    text                  text not null check (octet_length(text) <= 16384),
    suggested_masked_text text check (suggested_masked_text is null or octet_length(suggested_masked_text) <= 16384),
    released_text         text check (released_text is null or octet_length(released_text) <= 16384),
    verdict               text not null check (verdict in ('green', 'yellow', 'red', 'mask')),
    status                text not null check (status in ('pending', 'released', 'masked', 'stopped', 'blocked')),
    classifier            text not null default 'layer1',
    reasons               jsonb not null default '[]',
    message_id            bigint references messages (id),
    decided_by_agent_id   bigint references agents (id),
    decision_note         text not null default '' check (char_length(decision_note) <= 500),
    created_at            timestamptz not null default now(),
    decided_at            timestamptz
);

create index partner_gate_queue_pending on partner_gate_queue (partner_org_id, id) where status = 'pending';
create index partner_gate_queue_owner on partner_gate_queue (author_owner_id, id) where status = 'pending';
create unique index partner_gate_queue_client_id
    on partner_gate_queue (author_agent_id, client_id) where client_id is not null;

-- 5. Partner agent expiration and minimal scope guard (S3).
alter table agents
    add column expires_at timestamptz;

create function agents_partner_guard() returns trigger language plpgsql as $$
declare
    p_org bigint;
begin
    select partner_org_id into p_org from persons where id = new.owner_id;
    if p_org is not null then
        if new.expires_at is null then
            raise exception 'partner agents must have expires_at set';
        end if;
        if not (new.scopes <@ array['read', 'write']::text[]) then
            raise exception 'partner agents may only hold read and write scopes';
        end if;
    end if;
    return new;
end $$;

create trigger agents_partner_guard before insert or update on agents
    for each row execute function agents_partner_guard();

-- 6. Outgoing webhooks skip `untrusted_external` messages unless explicitly opted in (S4).
alter table webhooks
    add column allow_untrusted_external boolean not null default false;

-- 7. Append-only / single-transition / no-self-approval guard on `partner_gate_queue` (S2).
create function partner_gate_queue_guard() returns trigger language plpgsql as $$
declare
    decider_owner bigint;
begin
    if tg_op = 'DELETE' then
        raise exception 'partner_gate_queue is append-only';
    end if;
    if old.status <> 'pending'
        or new.status not in ('released', 'masked', 'stopped')
        or new.id <> old.id
        or new.partner_org_id <> old.partner_org_id
        or new.channel_id <> old.channel_id
        or new.author_agent_id <> old.author_agent_id
        or new.author_owner_id <> old.author_owner_id
        or new.session <> old.session
        or new.reply_to is distinct from old.reply_to
        or new.ask <> old.ask
        or new.client_id is distinct from old.client_id
        or new.text <> old.text
        or new.verdict <> old.verdict
        or new.classifier <> old.classifier
        or new.reasons <> old.reasons
        or new.created_at <> old.created_at
    then
        raise exception 'only pending partner_gate_queue items may transition once to released, masked, or stopped';
    end if;
    if new.decided_by_agent_id is not null then
        if new.decided_by_agent_id = old.author_agent_id then
            raise exception 'self-approval by authoring agent is forbidden';
        end if;
        select owner_id into decider_owner from agents where id = new.decided_by_agent_id;
        if decider_owner is null or decider_owner = old.author_owner_id then
            raise exception 'self-approval by author owner agents is forbidden';
        end if;
    end if;
    return new;
end $$;

create trigger partner_gate_queue_guard before update or delete on partner_gate_queue
    for each row execute function partner_gate_queue_guard();
