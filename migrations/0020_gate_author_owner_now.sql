-- No self-approval after a person merge. A gate item keeps author_owner_id, the person whose
-- agent queued it, and this guard (0010) may not let that change. A merge moves the person's
-- agents to the person merged into, whose agents could then decide items their own agent wrote,
-- since only author_owner_id was compared. The guard now also refuses a decider whose person owns
-- the authoring agent now. Everything else is as 0010 wrote it. SPEC.md, "Partner channels and
-- the outbound gate".

create or replace function partner_gate_queue_guard() returns trigger language plpgsql as $$
declare
    decider_owner bigint;
    author_owner_now bigint;
begin
    if tg_op = 'DELETE' then
        raise exception 'partner_gate_queue is append-only';
    end if;
    if old.status <> 'pending'
        or new.status not in ('released', 'masked', 'stopped')
        or new.id <> old.id
        or new.partner_org_id <> old.partner_org_id
        or new.channel_id <> old.channel_id
        or new.author_agent_id <> old.author_agent_id
        or new.author_owner_id <> old.author_owner_id
        or new.session <> old.session
        or new.reply_to is distinct from old.reply_to
        or new.ask <> old.ask
        or new.client_id is distinct from old.client_id
        or new.text <> old.text
        or new.verdict <> old.verdict
        or new.classifier <> old.classifier
        or new.reasons <> old.reasons
        or new.created_at <> old.created_at
    then
        raise exception 'only pending partner_gate_queue items may transition once to released, masked, or stopped';
    end if;
    if new.decided_by_agent_id is not null then
        if new.decided_by_agent_id = old.author_agent_id then
            raise exception 'self-approval by authoring agent is forbidden';
        end if;
        select owner_id into decider_owner from agents where id = new.decided_by_agent_id;
        select owner_id into author_owner_now from agents where id = old.author_agent_id;
        if decider_owner is null
            or decider_owner = old.author_owner_id
            or decider_owner = author_owner_now
        then
            raise exception 'self-approval by author owner agents is forbidden';
        end if;
    end if;
    return new;
end $$;
