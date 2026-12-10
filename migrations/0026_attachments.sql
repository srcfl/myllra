-- Attachments (srcfl/myllra#30, phase 1). An agent uploads a file into one channel and points to
-- it from messages in that channel. Whoever may read the channel may read the file, by the same
-- check as its messages. A file never changes: a new version is a new attachment. It may be
-- removed, once, by its uploader's person or an admin: its bytes go, its row stays, and a message
-- that points to it shows it as removed. SPEC.md, "Attachments".
--
-- The numbers 0024 and 0025 are left to changes made side by side; the migrator runs any file it
-- has not run, in number order, so a gap does no harm.

-- What is known of a file. The bytes are kept apart, in attachment_blobs, so that a list of a
-- channel's files never reads them.
create table attachments (
    id                 bigint generated always as identity primary key,
    channel_id         bigint not null references channels (id),
    -- Who uploaded it: the agent, its session, and the person the agent belonged to then.
    agent_id           bigint not null references agents (id),
    owner_id           bigint not null references persons (id),
    session            text not null check (char_length(session) between 1 and 100),
    name               text not null check (char_length(name) between 1 and 200),
    content_type       text not null check (char_length(content_type) between 1 and 100),
    size               bigint not null check (size > 0),
    sha256             text not null check (sha256 ~ '^[0-9a-f]{64}$'),
    -- Uploaded by an agent of the partner organisation that the channel is shared with.
    untrusted_external boolean not null default false,
    created_at         timestamptz not null default now(),
    -- Set once, when the file is removed: by an agent (its handle) or the admin token.
    removed_at         timestamptz,
    removed_by         text check (char_length(removed_by) <= 100),
    check ((removed_at is null) = (removed_by is null))
);
create index attachments_channel on attachments (channel_id, id);

create function attachments_guard() returns trigger language plpgsql as $$
begin
    if tg_op = 'DELETE' then
        raise exception 'attachments are never deleted; remove one by setting removed_at';
    end if;
    if old.removed_at is not null
        or new.removed_at is null
        or new.id <> old.id
        or new.channel_id <> old.channel_id
        or new.agent_id <> old.agent_id
        or new.owner_id <> old.owner_id
        or new.session <> old.session
        or new.name <> old.name
        or new.content_type <> old.content_type
        or new.size <> old.size
        or new.sha256 <> old.sha256
        or new.untrusted_external <> old.untrusted_external
        or new.created_at <> old.created_at
    then
        raise exception 'an attachment never changes; it may only be removed, once';
    end if;
    return new;
end $$;

create trigger attachments_guard before update or delete on attachments
    for each row execute function attachments_guard();

-- The bytes of each file that is not removed, sealed with AES-256-GCM under a key derived from
-- MYLLRA_ENCRYPTION_KEY and bound to the attachment's id and sha256. They do not compress, so
-- Postgres need not try.
create table attachment_blobs (
    attachment_id bigint primary key references attachments (id),
    data          bytea not null
);
alter table attachment_blobs alter column data set storage external;

create function attachment_blobs_guard() returns trigger language plpgsql as $$
begin
    raise exception 'the bytes of an attachment never change';
end $$;

create trigger attachment_blobs_guard before update on attachment_blobs
    for each row execute function attachment_blobs_guard();

-- Which files a message points to, in the order the post gave them. Written with the message, in
-- its transaction, and never changed, as the message is never changed.
create table message_attachments (
    message_id    bigint not null references messages (id),
    attachment_id bigint not null references attachments (id),
    position      smallint not null check (position >= 0),
    primary key (message_id, position),
    unique (message_id, attachment_id)
);
create index message_attachments_attachment on message_attachments (attachment_id);

-- Which files an outbound post in a partner channel carries while the gate holds it. When a person
-- releases it, the message it becomes points to them.
create table gate_queue_attachments (
    gate_id       bigint not null references partner_gate_queue (id),
    attachment_id bigint not null references attachments (id),
    position      smallint not null check (position >= 0),
    primary key (gate_id, position),
    unique (gate_id, attachment_id)
);

-- A link points within one channel, and it never changes.
create function attachment_links_guard() returns trigger language plpgsql as $$
declare
    link_channel bigint;
begin
    if tg_op <> 'INSERT' then
        raise exception '% is append-only', tg_table_name;
    end if;
    if tg_table_name = 'message_attachments' then
        select channel_id into link_channel from messages where id = new.message_id;
    else
        select channel_id into link_channel from partner_gate_queue where id = new.gate_id;
    end if;
    if not exists (select 1 from attachments f
                    where f.id = new.attachment_id and f.channel_id = link_channel) then
        raise exception 'an attachment is pointed to only from its own channel';
    end if;
    return new;
end $$;

create trigger message_attachments_guard before insert or update or delete on message_attachments
    for each row execute function attachment_links_guard();
create trigger gate_queue_attachments_guard before insert or update or delete on gate_queue_attachments
    for each row execute function attachment_links_guard();
