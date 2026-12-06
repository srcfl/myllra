-- Chains of asks. An agent that posts an ask while its session holds a live claim on another ask
-- continues that ask's chain: the new ask names it in parent_ask and sits one hop further out. The
-- server refuses an ask that would go past hop 4, or that asks an agent which already asked
-- earlier in the same chain, so two bots cannot hand work back and forth for good. SPEC.md,
-- "Chains of asks".

alter table messages add column parent_ask bigint references messages (id);
alter table messages add column hop smallint not null default 0;
alter table messages add constraint messages_hop_range check (hop >= 0);
alter table messages add constraint messages_chain_shape
    check ((parent_ask is null) = (hop = 0) and (parent_ask is null or ask));

-- The chain fields never change either.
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
        or new.client_id is distinct from old.client_id
        or new.dedup_key is distinct from old.dedup_key
        or new.created_at <> old.created_at
        or new.parent_ask is distinct from old.parent_ask
        or new.hop <> old.hop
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
