-- A webhook that wakes an agent for an ask, and an agent that never answers, looks like a live
-- session that ignores its asks: the webhook keeps the session seen. The server keeps the oldest
-- wake the agent has not yet answered, so `GET /api/v1/webhooks` and `who` can say so. An answer is
-- any message the agent posts after the ask, or any claim it makes after the wake. SPEC.md,
-- "Webhooks".

alter table webhooks
    add column woke_at  timestamptz,
    add column woke_ask bigint references messages (id),
    add check ((woke_at is null) = (woke_ask is null));

-- For "has the agent posted since the ask" and "has it claimed since the wake".
create index messages_agent on messages (agent_id, id) where agent_id is not null;
create index claims_agent_claimed on claims (agent_id, claimed_at);
