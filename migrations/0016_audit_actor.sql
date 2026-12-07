-- Who did it. Each audit entry now names its actor: the admin token, an agent, a person in the
-- portal or at Google sign-in, or the server itself. The columns are nullable, so the entries
-- already in the log stay as they are and read as an unknown actor. No address and no secret is
-- kept here: for the admin token only the fixed label `admin-token`, for an agent its handle and
-- name, its session label and the client the session reported (a cleaned User-Agent, the MCP
-- clientInfo or the command line's version). SPEC.md, "Audit log".

alter table audit_log add column actor_type text
    check (actor_type in ('admin_token', 'agent', 'person', 'system'));
alter table audit_log add column actor_id text check (char_length(actor_id) <= 100);
alter table audit_log add column actor_name text check (char_length(actor_name) <= 100);
alter table audit_log add column actor_session text check (char_length(actor_session) <= 100);
alter table audit_log add column actor_client text check (char_length(actor_client) <= 200);

-- An entry without an actor type holds no other actor field either, so the old hash below can only
-- ever stand for an entry with no actor at all.
alter table audit_log add constraint audit_log_actor_whole check (
    actor_type is not null
    or (actor_id is null and actor_name is null and actor_session is null
        and actor_client is null));

create index audit_log_actor on audit_log (lower(actor_id)) where actor_id is not null;

-- The hash of an entry. One written without any actor field (everything before this migration)
-- is hashed exactly as migration 0013 did, so the chain over the old entries still holds. One with an
-- actor also covers the actor's fields, so that changing who did it breaks the chain like changing
-- what was done; and an actor taken off an entry changes its hash too.
create function audit_log_entry_hash_actor(
    prev_hash text, seq bigint, action text, target text, detail jsonb, created_at timestamptz,
    actor_type text, actor_id text, actor_name text, actor_session text, actor_client text
) returns text language sql stable
return case when actor_type is null and actor_id is null and actor_name is null
                 and actor_session is null and actor_client is null
    then audit_log_entry_hash(prev_hash, seq, action, target, detail, created_at)
    else encode(sha256(convert_to(jsonb_build_array(
        prev_hash, seq, action, target, detail,
        to_char(created_at at time zone 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
        actor_type, actor_id, actor_name, actor_session, actor_client
    )::text, 'UTF8')), 'hex')
end;

create or replace function audit_log_chain() returns trigger language plpgsql as $$
declare
    last_seq bigint;
    last_hash text;
begin
    perform pg_advisory_xact_lock(7586003);
    select a.seq, a.hash into last_seq, last_hash from audit_log a order by a.seq desc limit 1;
    new.seq := coalesce(last_seq, 0) + 1;
    new.prev_hash := coalesce(last_hash, repeat('0', 64));
    new.hash := audit_log_entry_hash_actor(
        new.prev_hash, new.seq, new.action, new.target, new.detail, new.created_at,
        new.actor_type, new.actor_id, new.actor_name, new.actor_session, new.actor_client);
    return new;
end $$;
