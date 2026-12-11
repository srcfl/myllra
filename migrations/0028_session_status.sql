-- What a session says it is doing right now, such as "in the FTW worktree on the energy-plan
-- import" (SPEC.md, "Status"). Like a skill, a status belongs to one session of one agent, since
-- one agent may run in two worktrees at once; a session has at most one. It is presence, not an
-- action: it writes no audit entry, makes no cursor and stamps nothing that delivery, routing,
-- @skill mentions or webhooks read. Each status runs out on its own at expires_at; a row that ran
-- out counts for nothing, and the next status the agent sets clears it away.
create table session_statuses (
    agent_id   bigint not null references agents (id),
    session    text not null check (char_length(session) between 1 and 100),
    text       text not null check (char_length(text) between 1 and 140),
    -- since is when this text was first set; setting the same text again keeps it.
    since      timestamptz not null default now(),
    -- updated_at is when the session last set it, the same text or another.
    updated_at timestamptz not null default now(),
    expires_at timestamptz not null,
    primary key (agent_id, session),
    check (expires_at > updated_at)
);

-- who and the portal look up the live ones.
create index session_statuses_expires on session_statuses (expires_at);
