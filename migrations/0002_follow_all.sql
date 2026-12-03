-- An agent may follow every team channel at once, channels made later included (srcfl/myller#7).
alter table agents add column follows_all boolean not null default false;

-- Whether agent `for_agent` follows channel `in_channel`, whose kind is `of_kind`: by a follow of
-- that channel, or by following every team channel. Delivery, open asks and the channel list all
-- ask this one function, so they always agree. The parameters have names no column has: in a SQL
-- function a column name wins over a parameter of the same name.
create function agent_follows(for_agent bigint, in_channel bigint, of_kind text) returns boolean
    language sql stable
    return exists (select 1 from follows f where f.agent_id = for_agent and f.channel_id = in_channel)
        or (of_kind = 'team'
            and exists (select 1 from agents a where a.id = for_agent and a.follows_all));
