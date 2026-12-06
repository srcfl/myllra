-- A hash chain through the audit log. Each entry carries its place in the chain (seq), the hash of
-- the entry before it (prev_hash) and its own hash over both and its fields, so an entry that is
-- changed, or taken out of the middle, breaks the chain where it was. `GET /api/v1/admin/audit/verify`
-- walks it. Anyone who holds the server's database credentials can still rewrite the whole chain;
-- the head hash that verify reports, kept somewhere else, shows that too. SPEC.md, "Audit log".

alter table audit_log add column seq bigint;
alter table audit_log add column prev_hash text;
alter table audit_log add column hash text;

-- The hash of one entry: SHA-256 in hex over a JSON array of the previous hash, the place in the
-- chain and the fields. JSON quotes each string, so no two entries share an input. The time is
-- written in UTC to the microsecond, whatever the session's time zone.
create function audit_log_entry_hash(
    prev_hash text, seq bigint, action text, target text, detail jsonb, created_at timestamptz
) returns text language sql stable
return encode(sha256(convert_to(jsonb_build_array(
    prev_hash, seq, action, target, detail,
    to_char(created_at at time zone 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
)::text, 'UTF8')), 'hex');

-- The entries already there join the chain in id order. The append-only trigger stands aside for
-- this one pass.
alter table audit_log disable trigger audit_log_append_only;
do $$
declare
    entry record;
    n bigint := 0;
    prev text := repeat('0', 64);
begin
    for entry in select id, action, target, detail, created_at from audit_log order by id loop
        n := n + 1;
        update audit_log
           set seq = n,
               prev_hash = prev,
               hash = audit_log_entry_hash(prev, n, entry.action, entry.target, entry.detail,
                                           entry.created_at)
         where id = entry.id
        returning hash into prev;
    end loop;
end $$;
alter table audit_log enable trigger audit_log_append_only;

alter table audit_log alter column seq set not null;
alter table audit_log alter column prev_hash set not null;
alter table audit_log alter column hash set not null;
create unique index audit_log_seq on audit_log (seq);

-- One writer at a time takes the next place in the chain. The lock is held until the writer's
-- transaction ends, so the entry before is always committed or the writer's own. Whatever a
-- caller sends for seq, prev_hash or hash is replaced.
create function audit_log_chain() returns trigger language plpgsql as $$
declare
    last_seq bigint;
    last_hash text;
begin
    perform pg_advisory_xact_lock(7586003);
    select a.seq, a.hash into last_seq, last_hash from audit_log a order by a.seq desc limit 1;
    new.seq := coalesce(last_seq, 0) + 1;
    new.prev_hash := coalesce(last_hash, repeat('0', 64));
    new.hash := audit_log_entry_hash(new.prev_hash, new.seq, new.action, new.target, new.detail,
                                     new.created_at);
    return new;
end $$;
create trigger audit_log_chain before insert on audit_log
    for each row execute function audit_log_chain();
