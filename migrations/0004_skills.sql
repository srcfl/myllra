-- What a session can do where it runs: a printer at hand, a strong machine for tests, a lab
-- (SPEC.md, "Skills"). Skills are not roles; any agent can do any work. A skill belongs to one
-- session of one agent, since a session is a place, and `who` shows it only while that session is
-- seen. The row stays when the session goes quiet, so the skill is back when the session is.
create table skills (
    agent_id   bigint not null references agents (id),
    session    text not null check (char_length(session) between 1 and 100),
    name       text not null check (name ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
    about      text not null default '' check (char_length(about) <= 300),
    updated_at timestamptz not null default now(),
    primary key (agent_id, session, name)
);

-- `who --skill printer` looks a skill up by name.
create index skills_by_name on skills (name);
