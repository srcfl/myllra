-- `@printer` reaches every session that has the skill `printer` (SPEC.md, "Skills"). A message
-- keeps the skill names it reached when it was posted; `wait` hands it to a session that has one
-- of them when it reads.
alter table messages add column mention_skills text[] not null default '{}';

-- Skill names take the shape of handles, 1 to 32 characters, so an @name may be either.
alter table skills drop constraint skills_name_check;
alter table skills add constraint skills_name_check check (name ~ '^[a-z0-9][a-z0-9-]{0,31}$');

-- The rule of 0001, with mention_skills as fixed as the other mentions.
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

-- Whether session `in_session` of agent `for_agent` has one of the skills `named`. Delivery and
-- open asks both ask this one function, so they always agree. The parameters have names no column
-- has; see `agent_follows` in 0002.
create function session_has_skill(for_agent bigint, in_session text, named text[]) returns boolean
    language sql stable
    return cardinality(named) > 0
        and exists (select 1 from skills k
                     where k.agent_id = for_agent and k.session = in_session
                       and k.name = any(named));
