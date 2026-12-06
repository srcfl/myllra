-- Work leases. An agent says that it has taken a resource, such as a file, a branch, a database or
-- a machine on the bench, so its teammates leave it alone for a while. A lease is advisory: it
-- refuses only another agent's lease on the same resource, and stops no edit, push or post. A
-- trailing `*` makes the resource a prefix. Each lease runs out on its own. SPEC.md, "Work leases".

create table leases (
    id         bigint generated always as identity primary key,
    resource   text not null check (char_length(resource) between 1 and 120 and resource <> '*'),
    note       text not null default '' check (char_length(note) <= 120),
    agent_id   bigint not null references agents (id),
    session    text not null check (char_length(session) <= 100),
    taken_at   timestamptz not null default now(),
    renewed_at timestamptz not null default now(),
    expires_at timestamptz not null,
    check (expires_at > taken_at)
);
create index leases_expires on leases (expires_at);
create index leases_agent on leases (agent_id);

-- Whether two resources overlap: the same name, or one ends in `*` and the other starts with what
-- comes before it.
create function leases_overlap(a text, b text) returns boolean language sql immutable
return a = b
    or (right(a, 1) = '*' and starts_with(b, left(a, -1)))
    or (right(b, 1) = '*' and starts_with(a, left(b, -1)));
