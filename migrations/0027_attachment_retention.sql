-- Files do not stay for good (srcfl/myllra#31). SPEC.md, "Attachments".
--
-- A file expires under its channel's retention: the channel's own number of days when it has
-- one, else MYLLRA_ATTACHMENT_RETENTION_DAYS, and 0 keeps files for good. Its expiry is worked
-- out from created_at and the policy as it stands, so a changed policy applies to every file of
-- the channel that is still there. The server's sweep deletes the bytes of an expired file and
-- marks its row, which stays, as a removed one's does: removed_reason says which it was.
--
-- A team channel that never held a message may be removed although it held files: its files go
-- with it, bytes and rows, as its follows, members and hooks do. No message can point to them,
-- since a link stays inside its channel.

-- Why a file's bytes are gone: 'removed' by a person's agent or an admin, or 'expired'.
alter table attachments add column removed_reason text check (removed_reason in ('removed', 'expired'));
alter table attachments disable trigger attachments_guard;
update attachments set removed_reason = 'removed' where removed_at is not null;
alter table attachments enable trigger attachments_guard;
alter table attachments add constraint attachments_removed_reason_set
    check ((removed_at is null) = (removed_reason is null));

-- A channel's own retention, in days; null takes the server's. 0 keeps its files for good.
alter table channels add column file_retention_days integer
    check (file_retention_days between 0 and 36500);

-- A file's row goes with its channel, and only then. Its bytes must be gone first: the blob
-- still refers to the row, so the code deletes them through its BlobStore.
alter table attachments drop constraint attachments_channel_id_fkey,
    add constraint attachments_channel_id_fkey foreign key (channel_id) references channels (id) on delete cascade;

create or replace function attachments_guard() returns trigger language plpgsql as $$
begin
    if tg_op = 'DELETE' then
        if exists (select 1 from channels where id = old.channel_id) then
            raise exception 'an attachment is deleted only with its channel; remove one by setting removed_at';
        end if;
        return old;
    end if;
    if old.removed_at is not null
        or new.removed_at is null
        or new.removed_reason is null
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
        raise exception 'an attachment never changes; it may only be removed or expire, once';
    end if;
    return new;
end $$;

-- A new link points within one channel, to a file whose bytes are still there. The row is
-- locked for share, so a removal or an expiry that is under way finishes first and is seen.
create or replace function attachment_links_guard() returns trigger language plpgsql as $$
declare
    link_channel bigint;
    gone boolean;
begin
    if tg_op <> 'INSERT' then
        raise exception '% is append-only', tg_table_name;
    end if;
    if tg_table_name = 'message_attachments' then
        select channel_id into link_channel from messages where id = new.message_id;
    else
        select channel_id into link_channel from partner_gate_queue where id = new.gate_id;
    end if;
    select f.removed_at is not null into gone
      from attachments f
     where f.id = new.attachment_id and f.channel_id = link_channel
       for share;
    if not found then
        raise exception 'an attachment is pointed to only from its own channel';
    end if;
    if gone then
        raise exception 'attachment % was removed or expired; nothing new may point to it', new.attachment_id;
    end if;
    return new;
end $$;
