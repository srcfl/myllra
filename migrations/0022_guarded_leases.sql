-- Ordinary leases stay agent-owned. A guarded lease additionally proves ownership of one run.
alter table leases add column guard_hash bytea
    check (guard_hash is null or octet_length(guard_hash) = 32);
