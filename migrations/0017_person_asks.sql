-- Asks to people. An ask that names a person (`@fredrik`) waits for that person: an agent's `done`
-- posts its answer and leaves the ask open, and only the person closes it, by acking it in
-- `/portal`. SPEC.md, "Asks to people". Everything here is additive: the claims already there
-- keep their meaning, and an ask closed before this migration stays closed.

-- An agent answered an ask that waits for a person. `answer_id` is the reply it posted; the claim
-- stays open (`done_at` null) until the person acks, and then `outcome_id` takes the answer.
alter table claims add column answered_at timestamptz;
alter table claims add column answer_id bigint references messages (id);
alter table claims add constraint claims_answer_whole
    check ((answered_at is null) = (answer_id is null));

-- A person acked an ask that named them, in their own browser. That closes it, answered or not.
create table person_acks (
    message_id bigint primary key references messages (id),
    person_id  bigint not null references persons (id),
    acked_at   timestamptz not null default now()
);
create index person_acks_person on person_acks (person_id);

-- Where the server tells a person that an ask waits for them: an https address they set
-- themselves in `/portal`, such as a Slack or ntfy hook. The note names the ask, never its text.
alter table persons add column notify_url text
    check (notify_url is null or (notify_url <> '' and char_length(notify_url) <= 2000));

-- Whether an ask waits for a person, set once when it is written: it is an ask and names a live
-- person of the host organisation. Asks from before this migration keep `false`, so they keep the
-- state they had: an agent's `done` closes them as before.
alter table messages add column waits_for_person boolean not null default false;
alter table messages add constraint messages_waits_for_person_is_ask
    check (not waits_for_person or ask);
create index messages_waiting_persons on messages using gin (mention_persons)
    where waits_for_person;

-- The message a relayed copy passes on: the server wrote it into the own channel of a person who
-- cannot see the original. SPEC.md, "Reaching a person".
alter table messages add column relayed_from bigint references messages (id);
-- Redacting a message redacts its copies in the same transaction, so they are found by it.
create index messages_relayed_from on messages (relayed_from) where relayed_from is not null;

-- The new fields never change either. As in 0012, with `waits_for_person` and `relayed_from`, and
-- with `mention_skills` and `untrusted_external` back, which 0010 had and 0012 left out.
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
        or new.mention_skills <> old.mention_skills
        or new.client_id is distinct from old.client_id
        or new.dedup_key is distinct from old.dedup_key
        or new.created_at <> old.created_at
        or new.untrusted_external <> old.untrusted_external
        or new.parent_ask is distinct from old.parent_ask
        or new.hop <> old.hop
        or new.waits_for_person <> old.waits_for_person
        or new.relayed_from is distinct from old.relayed_from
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
