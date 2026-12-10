-- A hook closes its own ask with a resolve (SPEC.md, "Hooks"). The ask is then done as after an
-- agent's done, so its claim row says so, but no agent did it: the row names the hook in hook_id
-- and has no agent. Only the server writes hook_id, so no agent can make a claim that looks like a
-- hook's, and nothing that counts what an agent did (a webhook's wake is answered by a claim of
-- its agent, migration 0015) takes a hook's claim for the agent's.
alter table claims alter column agent_id drop not null;
alter table claims add column hook_id bigint references hooks (id);
-- A claim is an agent's or a hook's, never both; a hook's is always done, never answered, and
-- carries no session.
alter table claims add constraint claims_agent_or_hook check (
    (agent_id is null) <> (hook_id is null)
    and (hook_id is null or (done_at is not null and answered_at is null and session = '')));
create index claims_hook on claims (hook_id) where hook_id is not null;
