-- Agent descriptions, per-person default routing fallback agent, and routing telemetry/feedback log.

alter table agents
    add column if not exists description text not null default '';

alter table persons
    add column if not exists default_agent_id bigint references agents(id) on delete set null;

-- Backfill existing persons with their oldest live agent as default.
update persons p
   set default_agent_id = (
       select a.id
         from agents a
        where a.owner_id = p.id
          and a.removed_at is null
        order by a.id asc
        limit 1
   )
 where p.default_agent_id is null
   and p.removed_at is null;

create table if not exists routing_events (
    id                bigserial primary key,
    caller_agent_id   bigint references agents(id) on delete set null,
    target_person_id  bigint references persons(id) on delete set null,
    target_query      text not null,
    intent            text not null default '',
    outcome           text not null check (outcome in ('matched', 'fallback_default', 'ambiguous_fallback', 'unroutable')),
    resolved_agent_id bigint references agents(id) on delete set null,
    reason            text not null,
    created_at        timestamptz not null default now()
);

create index if not exists routing_events_created_idx
    on routing_events (created_at desc, id desc);

create index if not exists routing_events_outcome_idx
    on routing_events (outcome, created_at desc, id desc);
